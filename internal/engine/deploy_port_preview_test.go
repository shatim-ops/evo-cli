// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/compose"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDeployUpdatePortReasonPriority(t *testing.T) {
	e, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
	e.Auth = nil
	ports := &compose.Project{UDPPorts: []int{53}}
	empty := &compose.Project{}
	for _, tc := range []struct {
		name, project, status, group string
		bound                        bool
		compose                      *compose.Project
		want                         sgrules.PortReason
	}{
		{"foreign before state", "other", "error", "", false, nil, "project_boundary"},
		{"unverified before state", "", "destroying", "", true, empty, "project_boundary"},
		{"error before compose", "", "error", "", false, nil, "invalid_vm_state"},
		{"destroying before zero ports", "", "destroying", "", false, empty, "invalid_vm_state"},
		{"no snapshot before no group", "", "running", "", false, nil, "compose_unreadable"},
		{"zero ports before auth", "", "running", "sg", false, empty, ""},
		{"no recorded group before auth", "", "running", "", false, ports, ""},
		{"no provider", "", "running", "sg", false, ports, "auth_or_permission"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &DeployUpdate{Deployment: state.DeploymentRecord{ProjectID: tc.project, Status: tc.status, SecurityGroupID: tc.group}, compose: tc.compose}
			p, err := e.UpdatePortPreview(t.Context(), u, "", tc.bound)
			status := "not_checked"
			if tc.want == "" {
				status = "not_applicable"
			}
			if err != nil || p.Status != status || p.Reason != tc.want || p.Rules == nil || len(p.Rules) != 0 {
				t.Fatalf("preview %+v, err %v", p, err)
			}
		})
	}
}

func TestDeployPortTokenFailure(t *testing.T) {
	e, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
	u := &DeployUpdate{Deployment: state.DeploymentRecord{SecurityGroupID: "sg"}, compose: &compose.Project{Ports: []int{80}}}
	for _, tc := range []struct {
		code string
		want sgrules.PortReason
	}{
		{clerrors.CodeAuthRequired, "auth_or_permission"},
		{clerrors.CodeAuthExpired, "auth_or_permission"},
		{clerrors.CodeAuthFailed, "auth_or_permission"},
		{clerrors.CodeAPIUnreachable, "cloud_read_failed"},
	} {
		e.Auth = &mockTokenProvider{err: fmt.Errorf("token: %w", clerrors.New(tc.code, "private", ""))}
		p, err := e.UpdatePortPreview(t.Context(), u, "", false)
		if err != nil || p.Status != "not_checked" || p.Reason != tc.want {
			t.Fatalf("token %s: preview %+v, err %v", tc.code, p, err)
		}
	}
	e.Cloud = nil
	p, err := e.UpdatePortPreview(t.Context(), u, "", false)
	if err != nil || p.Reason != "missing_parameters" {
		t.Fatalf("missing client: preview %+v, err %v", p, err)
	}
}
