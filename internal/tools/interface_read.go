// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func interfaceAttached(in *provision.Interface) bool {
	return in != nil && in.VM != nil && (in.VM.ID != "" || in.VM.Name != "")
}

func interfaceGroupLabels(in *provision.Interface) []string {
	out := make([]string, 0, len(in.SecurityGroups))
	for _, g := range in.SecurityGroups {
		if label := firstNonEmptyStr(g.Name, g.ID); label != "" {
			out = append(out, label)
		}
	}
	return out
}

func interfaceCardSubnet(in *provision.Interface) map[string]any {
	if in == nil || in.Subnet == nil {
		return nil
	}
	sub := map[string]any{}
	if in.Subnet.ID != "" {
		sub["id"] = in.Subnet.ID
	}
	if in.Subnet.Name != "" {
		sub["name"] = in.Subnet.Name
	}
	if in.Subnet.Address != "" {
		sub["cidr"] = in.Subnet.Address
	}
	if in.Subnet.State != "" {
		sub["state"] = in.Subnet.State
	}
	if in.Subnet.RoutedNetwork != nil {
		sub["routed_network"] = *in.Subnet.RoutedNetwork
	}
	if len(sub) == 0 {
		return nil
	}
	return sub
}

func interfaceCardFloatingIP(in *provision.Interface) map[string]any {
	if in == nil || in.FloatingIP == nil {
		return nil
	}
	fip := map[string]any{}
	if in.FloatingIP.ID != "" {
		fip["id"] = in.FloatingIP.ID
	}
	if in.FloatingIP.Name != "" {
		fip["name"] = in.FloatingIP.Name
	}
	if in.FloatingIP.IPAddress != "" {
		fip["ip_address"] = in.FloatingIP.IPAddress
	}
	if in.FloatingIP.State != "" {
		fip["state"] = in.FloatingIP.State
	}
	if len(fip) == 0 {
		return nil
	}
	return fip
}

func projectInterfaceCard(in *provision.Interface) map[string]any {
	attached := interfaceAttached(in)
	out := map[string]any{
		"id":                    in.ID,
		"name":                  in.Name,
		"state":                 in.State,
		"type":                  in.Type,
		"primary":               in.Primary,
		"ip_address":            in.IPAddress,
		"free":                  !attached,
		"security_groups":       interfaceGroups(in),
		"allowed_address_pairs": interfacePairs(in),
	}
	if in.Description != "" {
		out["description"] = in.Description
	}
	if attached {
		vm := map[string]any{}
		if in.VM.ID != "" {
			vm["id"] = in.VM.ID
		}
		if in.VM.Name != "" {
			vm["name"] = in.VM.Name
		}
		if in.VM.State != "" {
			vm["state"] = in.VM.State
		}
		out["vm"] = vm
	}
	if sub := interfaceCardSubnet(in); sub != nil {
		out["subnet"] = sub
	}
	if fip := interfaceCardFloatingIP(in); fip != nil {
		out["floating_ip"] = fip
	}
	if in.CreatedTime != "" {
		out["created_time"] = in.CreatedTime
	}
	if in.ModifiedTime != "" {
		out["modified_time"] = in.ModifiedTime
	}
	return out
}

// handleListInterfaces lists project network interfaces, including free ones.
func (s *Registry) handleListInterfaces(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	ifaces, err := eng.Cloud.ListInterfaces(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	out := make([]map[string]any, 0, len(ifaces))
	for _, in := range ifaces {
		if in == nil {
			continue
		}
		attached := interfaceAttached(in)
		row := map[string]any{
			"id":              in.ID,
			"name":            in.Name,
			"ip_address":      in.IPAddress,
			"state":           in.State,
			"type":            in.Type,
			"primary":         in.Primary,
			"free":            !attached,
			"security_groups": interfaceGroupLabels(in),
		}
		if in.FloatingIP != nil && in.FloatingIP.IPAddress != "" {
			row["floating_ip"] = in.FloatingIP.IPAddress
		}
		if attached {
			if in.VM.ID != "" {
				row["vm_id"] = in.VM.ID
			}
			if in.VM.Name != "" {
				row["vm_name"] = in.VM.Name
			}
		}
		if in.Subnet != nil {
			if in.Subnet.ID != "" {
				row["subnet_id"] = in.Subnet.ID
			}
			if in.Subnet.Name != "" {
				row["subnet_name"] = in.Subnet.Name
			}
		}
		out = append(out, row)
	}
	return toJSON(map[string]any{"interfaces": out}), false
}

// handleInterfaceGet reads one network interface by UUID from the project's
// full interface list so project scoping is always enforced without probing
// foreign projects.
func (s *Registry) handleInterfaceGet(ctx context.Context, args map[string]any) (string, bool) {
	id := strings.TrimSpace(stringArg(args, "interface_id"))
	if id == "" {
		return usageT("interface_id is required", "нужен interface_id"), true
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	ifaces, err := eng.Cloud.ListInterfaces(ctx, eng.Config.ProjectID)
	if err != nil {
		return errResult(err), true
	}
	for _, in := range ifaces {
		if in != nil && in.ID == id {
			return toJSON(projectInterfaceCard(in)), false
		}
	}
	return errResult(clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("interface %s not found", "интерфейс %s не найден", quoteCloud(id)),
		i18n.T("list_interfaces shows the network interfaces of the project.",
			"Сетевые интерфейсы проекта показывает list_interfaces."))), true
}
