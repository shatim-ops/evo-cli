// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func extractEngineWarnings(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		for _, prefix := range []string{"Warning: ", "Предупреждение: "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				out = append(out, rest)
				break
			}
		}
	}
	return out
}

func TestDeployGateWarnsAboutSSHWhenPreviewTokenFails(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			e, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
			e.Auth = &mockTokenProvider{err: errors.New("token unavailable")}
			var out bytes.Buffer
			e.Printer = output.NewWithWriter(&out, output.ModePlain, false)
			network := vmNetwork{SecurityGroupID: "sg", group: &provision.SecurityGroup{
				ID: "sg", Name: "web", Rules: []provision.SGRule{
					{Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80"},
					{Direction: "egress", IPProtocol: "any", RemoteIPPrefix: "0.0.0.0/0"},
				},
			}}
			ctx := context.WithValue(t.Context(), deployNetworkKey{}, &network)
			p := &CreatePreview{ProjectID: "p", VM: &deployplan.VMSpec{}}
			if err := e.previewNetwork(ctx, p, nil, nil, ""); err != nil {
				t.Fatalf("previewNetwork: %v", err)
			}
			fullOut := out.String()
			wantMsg := provision.GroupNoSSHWarning("web")
			got := extractEngineWarnings(fullOut)
			want := []string{wantMsg}
			if !slices.Equal(got, want) {
				t.Fatalf("SSH warnings = %q, want exact %q\nfull output:\n%s", got, want, fullOut)
			}
			if n := strings.Count(fullOut, wantMsg); n != 1 {
				t.Fatalf("SSH warning count in full output = %d, want 1\nfull output:\n%s", n, fullOut)
			}
			if !strings.Contains(fullOut, "security_group") {
				t.Errorf("missing separate deploy hint for security_group:\n%s", fullOut)
			}
		})
	}

	t.Run("json", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		e, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		e.Auth = &mockTokenProvider{err: errors.New("token unavailable")}
		var out bytes.Buffer
		e.Printer = output.NewWithWriter(&out, output.ModeJSON, false)
		network := vmNetwork{SecurityGroupID: "sg", group: &provision.SecurityGroup{
			ID: "sg", Name: "web", Rules: []provision.SGRule{
				{Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80"},
				{Direction: "egress", IPProtocol: "any", RemoteIPPrefix: "0.0.0.0/0"},
			},
		}}
		ctx := context.WithValue(t.Context(), deployNetworkKey{}, &network)
		p := &CreatePreview{ProjectID: "p", VM: &deployplan.VMSpec{}}
		if err := e.previewNetwork(ctx, p, nil, nil, ""); err != nil {
			t.Fatalf("previewNetwork: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &got); err != nil {
			t.Fatalf("invalid JSON warning %q: %v", out.String(), err)
		}
		if fields, _ := got["_untrusted"].([]any); len(fields) != 1 || fields[0] != "warning" {
			t.Fatalf("JSON warning marker = %v, want [warning]", got["_untrusted"])
		}
		if !slices.Equal(p.Warnings, []string{provision.GroupNoSSHWarning("web")}) {
			t.Fatalf("preview warnings after token failure = %v", p.Warnings)
		}
		if want := provision.GroupNoSSHWarning("web"); got["warning"] != want {
			t.Fatalf("JSON warning = %q, want exact %q", got["warning"], want)
		}
	})
}

// The create API answers 500 to UUIDs and to a request without an interface
// (seen live on 2026-10-14), so deploy must send names and a zone-matched
// subnet and security group, then open the compose ports.
func TestDeploy_CreateRequestUsesNamesAndZoneNetwork(t *testing.T) {
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "ru-moscow-1", Name: "ru.AZ-1"}, {ID: "az-2", Name: "ru.AZ-2"}}, nil
		},
		// The API leaves availability_zone_id empty: match by name.
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{{ID: "sn-2", Name: "Default_ru.AZ-2"}, {ID: "sn-1", Name: "Default_ru.AZ-1"}}, nil
		},
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{
				{ID: "sg-other", Name: "other-team-sg"},
				{ID: "sg-2", Name: "SSH-access_ru.AZ-2"},
				{ID: "sg-1", Name: "SSH-access_ru.AZ-1", Rules: []provision.SGRule{{Direction: "ingress", PortRange: "5432:5432"}}},
			}, nil
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.Region = "ru-moscow-1"
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	req := cloud.createReq
	if req.FlavorID != "" || req.ImageID != "" {
		t.Errorf("UUID fields sent: flavor_id=%q image_id=%q", req.FlavorID, req.ImageID)
	}
	// Sizing picks a flavor by ID; the API wants its name (422 on a UUID).
	if req.FlavorName != "small" || req.ImageName == "" {
		t.Errorf("names: flavor_name=%q (want small) image_name=%q", req.FlavorName, req.ImageName)
	}
	if len(req.Interfaces) != 1 {
		t.Fatalf("interfaces = %+v, want one", req.Interfaces)
	}
	in := req.Interfaces[0]
	if in.SubnetID != "sn-1" || len(in.SecurityGroups) != 1 || in.SecurityGroups[0] != "sg-1" {
		t.Errorf("interface = %+v, want subnet sn-1 and group sg-1 of ru.AZ-1", in)
	}
	for k, v := range req.ImageMetadata {
		if v == "" {
			t.Errorf("empty image metadata %q sent", k)
		}
	}

	// Host ports from compose: 5432 is already open in sg-1, 8080 is not.
	if len(cloud.addedRules) != 1 || cloud.addedRules[0].PortRange != "8080:8080" {
		t.Errorf("rules added = %+v, want only 8080:8080", cloud.addedRules)
	}
}

func resolveNetworkForTest(ctx context.Context, eng *Engine, projectID, zoneRef string) (vmNetwork, error) {
	n, err := eng.selectNetwork(ctx, projectID, zoneRef)
	if err == nil {
		n.warnGroupRules(ctx, eng)
	}
	return n, err
}

func TestResolveNetwork_NoSubnetInZone(t *testing.T) {
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "z3", Name: "ru.AZ-3"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{{ID: "sn-1", Name: "Default_ru.AZ-1"}, {ID: "sn-2", Name: "Default_ru.AZ-2"}}, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	if _, err := resolveNetworkForTest(context.Background(), eng, "p", "z3"); err == nil {
		t.Fatal("want an error when no subnet matches the zone, a VM in another zone's subnet does not boot")
	}
}

// Зона с enabled=false в списке зон не принимает ВМ (422 wrong_az): отказ
// до подсетей и групп, с открытыми зонами в подсказке.
func TestResolveNetwork_ClosedZone(t *testing.T) {
	closed := false
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "z1", Name: "ru.AZ-1", Enabled: &closed}, {ID: "z2", Name: "ru.AZ-2"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			t.Error("подсети читаются после отказа")
			return nil, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	_, err := resolveNetworkForTest(context.Background(), eng, "p", "z1")
	var ce *clerrors.CLIError
	if !errors.As(err, &ce) || ce.Code != clerrors.CodeConfigInvalid || !strings.Contains(ce.Hint, "ru.AZ-2") {
		t.Errorf("err = %v", err)
	}
}

// region — имя зоны вместо ID (ревью Fable на v1.0 — тогда отказ; с 1.2.2
// — одно правило с evo vm create, ResolveZoneRef): сеть ищется в зоне по её
// UUID, и ZoneID — этот UUID.
func TestResolveNetwork_ZoneByName(t *testing.T) {
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{{ID: "sn-2", Name: "Default_ru.AZ-2", AvailabilityZoneID: "z2"}}, nil
		},
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{{ID: "sg-2", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: "z2"}}, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	n, err := resolveNetworkForTest(context.Background(), eng, "p", "ru.AZ-2")
	if err != nil || n.ZoneID != "z2" || n.ZoneName != "ru.AZ-2" || n.SubnetID != "sn-2" || n.SecurityGroupID != "sg-2" {
		t.Errorf("network %+v, err %v", n, err)
	}
}

// Основная подсеть зоны (признак default из API) — раньше первой по порядку;
// подсеть без DNS-серверов берётся, но с предупреждением: ВМ не разрешит
// имена (документация, «Temporary failure in name resolution»).
func TestResolveNetwork_SubnetDefaultAndDNSWarning(t *testing.T) {
	empty := []any{}
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{
				{ID: "sn-a", Name: "app", AvailabilityZoneID: "z2"},
				{ID: "sn-main", Name: "main", AvailabilityZoneID: "z2", Default: true, DNSServers: &empty},
			}, nil
		},
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{{ID: "sg", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: "z2"}}, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	var buf bytes.Buffer
	eng.Printer = output.NewWithWriter(&buf, output.ModePlain, false)
	n, err := resolveNetworkForTest(context.Background(), eng, "p", "z2")
	if err != nil || n.SubnetID != "sn-main" {
		t.Fatalf("subnet = %q, %v; want the zone's main subnet", n.SubnetID, err)
	}
	if !strings.Contains(buf.String(), "DNS") {
		t.Errorf("no DNS warning: %q", buf.String())
	}
}

// Правила группы проверяются до превью: без входящего TCP 22 SSH не
// поднимется, без исходящего системного трафика ВМ не получит IP (с 07.2026).
// Предупреждение, не отказ.
func TestResolveNetwork_GroupRulesWarning(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, tc := range []struct {
			name     string
			rules    []provision.SGRule
			wantWarn bool
		}{
			{"группа по умолчанию", []provision.SGRule{
				{Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0"},
				{Direction: "egress", IPProtocol: "any", RemoteIPPrefix: "0.0.0.0/0"},
			}, false},
			{"только порт 80", []provision.SGRule{
				{Direction: "ingress", IPProtocol: "tcp", PortRange: "80:80", RemoteIPPrefix: "0.0.0.0/0"},
			}, true},
		} {
			t.Run(lang+"/"+tc.name, func(t *testing.T) {
				i18n.SetLang(lang)
				cloud := &mockCloudAPI{
					listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
						return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
					},
					listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
						return []*provision.Subnet{{ID: "sn", Name: "main", AvailabilityZoneID: "z2"}}, nil
					},
					listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
						return []*provision.SecurityGroup{{ID: "sg", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: "z2", Rules: tc.rules}}, nil
					},
				}
				eng, _ := newTestEngine(t, cloud, newMockDeployer())
				var buf bytes.Buffer
				eng.Printer = output.NewWithWriter(&buf, output.ModePlain, false)
				if _, err := resolveNetworkForTest(context.Background(), eng, "p", "z2"); err != nil {
					t.Fatal(err)
				}
				out := buf.String()
				if !tc.wantWarn {
					if out != "" {
						t.Errorf("unexpected warning: %q", out)
					}
					return
				}
				got := extractEngineWarnings(out)
				want := []string{
					provision.GroupNoSSHWarning("SSH-access_ru.AZ-2"),
					provision.GroupNoEgressWarning("SSH-access_ru.AZ-2"),
				}
				if !slices.Equal(got, want) {
					t.Errorf("warnings = %q, want exact %q\nfull output:\n%s", got, want, out)
				}
				for _, lit := range []string{"TCP 22", "169.254.169.254/32"} {
					if !strings.Contains(out, lit) {
						t.Errorf("no %q in output:\n%s", lit, out)
					}
				}
			})
		}
	}
}

// When a zone has several non-default security groups, every group name in
// the list and the chosen group name are quoted with strconv.Quote so commas
// and quotes inside a name keep exact boundaries.
func TestResolveNetwork_MultipleSecurityGroupsQuotesNames(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	const (
		nameWithComma = "alpha, beta"
		nameWithQuote = `gamma"delta`
	)
	allOKRules := []provision.SGRule{
		{Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0"},
		{Direction: "egress", IPProtocol: "any", RemoteIPPrefix: "0.0.0.0/0"},
	}

	wantList := strconv.Quote(nameWithComma) + ", " + strconv.Quote(nameWithQuote)
	wantChosen := strconv.Quote(nameWithComma)

	for _, tc := range []struct {
		lang string
		want string
	}{
		{
			i18n.EN,
			fmt.Sprintf("several security groups in zone ru.AZ-2 (%s), none is the zone's default group: took %s; deploy opens the compose ports in it. Set security_group in .evo.yaml to choose",
				wantList, wantChosen),
		},
		{
			i18n.RU,
			fmt.Sprintf("в зоне ru.AZ-2 несколько групп безопасности (%s), группы по умолчанию среди них нет: взята %s, в ней deploy откроет порты compose. Выбрать другую — security_group в .evo.yaml",
				wantList, wantChosen),
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			cloud := &mockCloudAPI{
				listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
					return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
				},
				listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
					return []*provision.Subnet{{ID: "sn", Name: "main", AvailabilityZoneID: "z2"}}, nil
				},
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return []*provision.SecurityGroup{
						{ID: "sg-2", Name: nameWithQuote, AvailabilityZoneID: "z2", Rules: allOKRules},
						{ID: "sg-1", Name: nameWithComma, AvailabilityZoneID: "z2", Rules: allOKRules},
					}, nil
				},
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			var buf bytes.Buffer
			eng.Printer = output.NewWithWriter(&buf, output.ModePlain, false)
			n, err := resolveNetworkForTest(context.Background(), eng, "p", "z2")
			if err != nil {
				t.Fatal(err)
			}
			if n.SecurityGroup != nameWithComma {
				t.Fatalf("chosen group = %q, want %q", n.SecurityGroup, nameWithComma)
			}
			got := extractEngineWarnings(buf.String())
			if !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("warnings = %q, want exact %q\nfull output:\n%s", got, []string{tc.want}, buf.String())
			}
		})
	}
}

func TestRandomPassword_HasEveryClass(t *testing.T) {
	for i := 0; i < 50; i++ {
		p := randomPassword(16)
		if len(p) != 16 ||
			!strings.ContainsAny(p, "abcdefghijkmnpqrstuvwxyz") ||
			!strings.ContainsAny(p, "ABCDEFGHJKLMNPQRSTUVWXYZ") ||
			!strings.ContainsAny(p, "23456789") ||
			!strings.ContainsAny(p, "!@#$%_-") {
			t.Fatalf("weak password %q", p)
		}
	}
}

// Группа безопасности для новой ВМ не зависит от порядка списка API: сперва
// Default зоны, затем единственная, затем первая по имени. Раньше бралась
// первая по порядку — в тестовом проекте это была группа другого сервиса,
// и deploy открыл в ней порт 80 для 0.0.0.0/0 (QA r4 Q3).
func TestResolveNetwork_SecurityGroupChoice(t *testing.T) {
	zones := func(context.Context) ([]*provision.AvailabilityZone, error) {
		return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
	}
	subnets := func(context.Context, string) ([]*provision.Subnet, error) {
		return []*provision.Subnet{{ID: "sn-2", Name: "Default_ru.AZ-2", AvailabilityZoneID: "z2"}}, nil
	}
	groups := []*provision.SecurityGroup{
		{ID: "sg-other", Name: "other-team-sg", AvailabilityZoneID: "z2"},
		{ID: "sg-def", Name: "Default_ru.AZ-2", AvailabilityZoneID: "z2"},
		{ID: "sg-ssh", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: "z2"},
		{ID: "sg-az1", Name: "Default_ru.AZ-1", AvailabilityZoneID: "z1"},
	}
	for _, tc := range []struct {
		name, configured string
		groups           []*provision.SecurityGroup
		want             string
		wantErr          bool
	}{
		{"Default зоны, а не первая по порядку", "", groups, "sg-def", false},
		// Группа зоны по умолчанию у Cloud.ru — SSH-access_<зона> (документация
		// «Группы безопасности»), а не чужая группа, первая по алфавиту:
		// 16.10.2026 deploy открывал порты в other-team-sg.
		{"SSH-access_<зона> — группа по умолчанию", "", []*provision.SecurityGroup{groups[2], groups[0]}, "sg-ssh", false},
		// Признак default из API сильнее имён.
		{"признак default из API", "", []*provision.SecurityGroup{
			groups[0], groups[1], {ID: "sg-flag", Name: "web", AvailabilityZoneID: "z2", Default: true},
		}, "sg-flag", false},
		{"без группы по умолчанию — первая по имени", "", []*provision.SecurityGroup{
			{ID: "sg-web", Name: "web", AvailabilityZoneID: "z2"}, groups[0],
		}, "sg-other", false},
		{"security_group по имени", "SSH-access_ru.AZ-2", groups, "sg-ssh", false},
		{"security_group по UUID", "sg-other", groups, "sg-other", false},
		{"security_group, которой нет", "nope", groups, "", true},
		// Ревью Grok на #67: явная группа другой зоны не берётся.
		{"security_group из другой зоны", "Default_ru.AZ-1", groups, "", true},
		// «DefaultWeb» — не группа Default зоны: берётся первая по имени.
		{"префикс Default — не Default", "", []*provision.SecurityGroup{
			{ID: "sg-dweb", Name: "DefaultWeb", AvailabilityZoneID: "z2"},
			{ID: "sg-app", Name: "app", AvailabilityZoneID: "z2"},
		}, "sg-app", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sgs := tc.groups
			cloud := &mockCloudAPI{
				listAvailabilityZonesFn: zones,
				listSubnetsFn:           subnets,
				listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
					return sgs, nil
				},
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.SecurityGroup = tc.configured
			n, err := resolveNetworkForTest(context.Background(), eng, "p", "z2")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got group %s", n.SecurityGroupID)
				}
				return
			}
			if err != nil || n.SecurityGroupID != tc.want {
				t.Fatalf("group = %q, %v; want %s", n.SecurityGroupID, err, tc.want)
			}
		})
	}
}

// Релизный аудит, A-001: группа из security_group: в .evo.yaml — та, что
// deploy берёт для ВМ и портов compose (resolveNetwork), а не группа зоны по
// умолчанию.
func TestResolveNetwork_SecurityGroupFromProjectFile(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	project := filepath.Join(t.TempDir(), config.ProjectFileName)
	if err := os.WriteFile(project, []byte("security_group: web-sg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.ResolveWithSources(config.Options{ProjectFile: project})
	if err != nil {
		t.Fatal(err)
	}
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "z2", Name: "ru.AZ-2"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{{ID: "sn-2", Name: "Default_ru.AZ-2", AvailabilityZoneID: "z2"}}, nil
		},
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{
				{ID: "sg-ssh", Name: "SSH-access_ru.AZ-2", AvailabilityZoneID: "z2"},
				{ID: "sg-web", Name: "web-sg", AvailabilityZoneID: "z2"},
			}, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.SecurityGroup = cfg.SecurityGroup
	n, err := resolveNetworkForTest(context.Background(), eng, "p", "z2")
	if err != nil || n.SecurityGroupID != "sg-web" {
		t.Fatalf("group = %q, %v; want sg-web from .evo.yaml", n.SecurityGroupID, err)
	}
}

// evo deploy --region (and CLOUDRU_REGION, region: of .evo.yaml) takes the
// zone's name, in any case, as evo vm create and MCP provision do
// (provision.ResolveZone, review of the zone in 1.2.1): the VM, its boot
// floating IP and the record go to the zone's UUID, with the zone's subnet
// and group. Before, a name was refused with "the zone ID is expected".
func TestDeploy_ZoneByName(t *testing.T) {
	var fipZone string
	cloud := &mockCloudAPI{
		listAvailabilityZonesFn: func(context.Context) ([]*provision.AvailabilityZone, error) {
			return []*provision.AvailabilityZone{{ID: "ru-moscow-1", Name: "ru.AZ-1"}, {ID: "az-2", Name: "ru.AZ-2"}}, nil
		},
		listSubnetsFn: func(context.Context, string) ([]*provision.Subnet, error) {
			return []*provision.Subnet{{ID: "sn-2", Name: "Default_ru.AZ-2"}, {ID: "sn-1", Name: "Default_ru.AZ-1"}}, nil
		},
		listSecurityGroupsFn: func(context.Context, string) ([]*provision.SecurityGroup, error) {
			return []*provision.SecurityGroup{{ID: "sg-2", Name: "SSH-access_ru.AZ-2"}, {ID: "sg-1", Name: "SSH-access_ru.AZ-1"}}, nil
		},
		createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			fipZone = req.AvailabilityZoneID
			return &provision.FloatingIP{ID: "fip-1", Name: req.Name, IPAddress: "127.0.0.1", State: "available"}, nil
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.Region = "RU.az-2"
	if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	req := cloud.createReq
	if req.AvailabilityZoneID != "az-2" || len(req.Interfaces) != 1 || req.Interfaces[0].SubnetID != "sn-2" {
		t.Errorf("create: zone %q, interfaces %+v", req.AvailabilityZoneID, req.Interfaces)
	}
	if fipZone != "az-2" {
		t.Errorf("boot floating IP in zone %q", fipZone)
	}
	if rec := readActive(t, dir); rec == nil || rec.Region != "az-2" {
		t.Errorf("record: %+v", rec)
	}
}

// A name no listed zone has, and a name with the zone list unread: refused
// before the consent and anything created — USAGE naming the zones, or the
// error of the list. A UUID the list lacks goes on as before (the create
// call answers for it).
func TestDeploy_UnknownZoneNameRefused(t *testing.T) {
	zones := func(context.Context) ([]*provision.AvailabilityZone, error) {
		return []*provision.AvailabilityZone{{ID: "ru-moscow-1", Name: "ru.AZ-1"}}, nil
	}
	unread := func(context.Context) ([]*provision.AvailabilityZone, error) {
		return nil, errors.New("connection reset")
	}
	for _, tc := range []struct {
		name   string
		list   func(context.Context) ([]*provision.AvailabilityZone, error)
		reason string
		text   string
	}{
		{"ru.AZ-9", zones, clerrors.CodeUsage, "ru.AZ-1"},
		{"ru.AZ-2", unread, "", "connection reset"},
	} {
		cloud := &mockCloudAPI{listAvailabilityZonesFn: tc.list}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.Region = tc.name
		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		text := fmt.Sprint(err)
		var ce *clerrors.CLIError
		if errors.As(err, &ce) {
			text += " " + ce.Hint
		}
		if err == nil || !strings.Contains(text, tc.text) || tc.reason != "" && clerrors.Reason(err) != tc.reason {
			t.Errorf("%s: %v", tc.name, err)
		}
		if cloud.createCalled {
			t.Errorf("%s: VM created", tc.name)
		}
	}
}

// The one rule of a zone named for a new VM (ResolveZoneRef): a name or a
// UUID of the list, in any case; a UUID without the list, or not in it, as
// given; a name without the list, or not in it, refused; nothing named,
// nothing resolved.
func TestResolveZoneRef(t *testing.T) {
	const az2 = "00000000-0000-4000-8000-0000000000a2"
	const other = "00000000-0000-4000-8000-0000000000ff"
	zones := []*provision.AvailabilityZone{{ID: az2, Name: "ru.AZ-2"}}
	unread := errors.New("connection reset")
	for _, tc := range []struct {
		zones   []*provision.AvailabilityZone
		listErr error
		ref     string
		wantID  string
		wantErr string
	}{
		{zones, nil, "ru.az-2", az2, ""},
		{zones, nil, az2, az2, ""},
		{zones, nil, other, "", ""},
		{nil, unread, other, "", ""},
		{nil, nil, "ru.AZ-2", "", "ru.AZ-2"},
		{nil, nil, az2, "", ""},
		{zones, nil, "", "", ""},
		{nil, unread, "ru.AZ-2", "", "connection reset"},
		{zones, nil, "ru.AZ-9", "", "ru.AZ-9"},
	} {
		zone, err := ResolveZoneRef(tc.zones, tc.listErr, tc.ref)
		id := ""
		if zone != nil {
			id = zone.ID
		}
		if id != tc.wantID || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%q (list %v, %v): zone %q, err %v", tc.ref, len(tc.zones), tc.listErr, id, err)
		}
	}
}
