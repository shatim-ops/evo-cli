// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestCheckManualIntentScope_TargetValidation(t *testing.T) {
	cfg := config.Config{ProjectID: "11111111-1111-1111-1111-111111111111"}
	cases := []struct {
		name string
		in   intent.Intent
		cfg  config.Config
		want bool
	}{
		{
			name: "redis_create valid name",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "redis_create empty name with unrecognized target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "", Target: "bogus=value", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create empty name with declared auxiliary target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "", Target: "subnet_id=sub-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with unrecognized target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "bogus=value", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with empty target value refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "subnet_id=", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create valid name with bare target refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1", Target: "subnet_id", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_create whitespace name refused",
			in:   intent.Intent{Tool: "redis_create", Name: "   ", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "backup_create without vm_id or disk_id refused",
			in:   intent.Intent{Tool: "backup_create", Name: "daily", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "backup_create valid name and vm_id source target",
			in:   intent.Intent{Tool: "backup_create", Name: "daily", Target: "vm_id=vm-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "backup_create valid name and disk_id source target",
			in:   intent.Intent{Tool: "backup_create", Name: "daily", Target: "disk_id=disk-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "secret_add_version valid path target",
			in:   intent.Intent{Tool: "secret_add_version", Target: "path=app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "secret_add_version unrecognized target refused",
			in:   intent.Intent{Tool: "secret_add_version", Target: "other=app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "secret_add_version name without target refused",
			in:   intent.Intent{Tool: "secret_add_version", Name: "app/db", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "ar_delete valid id target",
			in:   intent.Intent{Tool: "ar_delete", Target: "id=reg-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "ar_delete name without target refused",
			in:   intent.Intent{Tool: "ar_delete", Name: "reg-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "ca_start valid name",
			in:   intent.Intent{Tool: "ca_start", Name: "web", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: true,
		},
		{
			name: "ca_start unrecognized target refused",
			in:   intent.Intent{Tool: "ca_start", Name: "web", Target: "bogus=1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "k8s_add_addon ID-targeted tool refused even without target",
			in:   intent.Intent{Tool: "k8s_add_addon", Name: "ingress", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "snat_create protected network create refused",
			in:   intent.Intent{Tool: "snat_create", Name: "gw-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "redis_list read-only project tool refused",
			in:   intent.Intent{Tool: "redis_list", Name: "cache-1", ProjectID: cfg.ProjectID},
			cfg:  cfg,
			want: false,
		},
		{
			name: "empty config project refused",
			in:   intent.Intent{Tool: "redis_create", Name: "cache-1"},
			cfg:  config.Config{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckManualIntentScope(tc.in, tc.cfg)
			if (err == nil) != tc.want {
				t.Fatalf("CheckManualIntentScope(%+v) = %v, want ok=%v", tc.in, err, tc.want)
			}
		})
	}
}
