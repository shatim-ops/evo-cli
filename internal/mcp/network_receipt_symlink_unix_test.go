// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package mcp

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Replacing a create receipt file in intents/made/ or intents/ with a symlink
// must fail closed over MCP JSON-RPC with isError=true, reason=CONFIG_INVALID,
// 0 POSTs, and without opening or modifying the external target file.
func TestMCP_NetworkCreateSymlinkReceiptFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		resName string
		target  string
	}{
		{
			name:    "dns_record_create",
			tool:    "dns_record_create",
			args:    map[string]any{"zone_id": mcpNetZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.10"},
			resName: "www\x00a",
			target:  "zone_id=" + mcpNetZone,
		},
		{
			name:    "vpc_route_create",
			tool:    "vpc_route_create",
			args:    map[string]any{"vpc_id": mcpNetVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": mcpNetVIP},
			resName: "192.0.2.0/24",
			target:  "vpc_id=" + mcpNetVPC,
		},
		{
			name:    "snat_create",
			tool:    "snat_create",
			args:    map[string]any{"name": "nat-mcp", "availability_zone_id": mcpNetAZ},
			resName: "nat-mcp",
			target:  "availability_zone_id=" + mcpNetAZ,
		},
	}

	for _, tc := range cases {
		for _, loc := range []string{"made_receipt", "intent_receipt"} {
			t.Run(tc.name+"/"+loc, func(t *testing.T) {
				api := &mcpNetworkTestAPI{}
				s, root := newMCPNetworkServer(t, api)

				outsideDir := t.TempDir()
				outsideTarget := filepath.Join(outsideDir, "external-target.json")
				sentinel := []byte(`{"sentinel":"untouched-external-file"}`)
				if err := os.WriteFile(outsideTarget, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}

				switch loc {
				case "made_receipt":
					seedArgs := maps.Clone(tc.args)
					if tl, _ := s.reg.Lookup(tc.tool); tl.Decl.BindCreatePreview {
						preview, _, _ := callMCPTool(t, s, tc.tool, tc.args)
						seedArgs["preview_id"] = preview["preview_id"]
					}
					seedArgs["confirmed"] = true
					_, seedText, seedErr := callMCPTool(t, s, tc.tool, seedArgs)
					if seedErr || api.posts.Load() != 1 {
						t.Fatalf("seed %s failed: isErr=%v posts=%d text=%s", tc.tool, seedErr, api.posts.Load(), seedText)
					}
					madeFiles, err := filepath.Glob(filepath.Join(tools.MadeDir(root), "*.json"))
					if err != nil || len(madeFiles) != 1 {
						t.Fatalf("expected 1 made receipt, got %v (err=%v)", madeFiles, err)
					}
					if err := os.Remove(madeFiles[0]); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, madeFiles[0]); err != nil {
						t.Fatal(err)
					}
				case "intent_receipt":
					intentsDir := intent.Dir(root)
					opened, err := intent.Open(intentsDir, intent.Intent{
						Tool:      tc.tool,
						Name:      tc.resName,
						Target:    tc.target,
						ProjectID: mcpNetProject,
						PID:       99999999,
						Counts:    true,
						Sent:      true,
						Ended:     true,
						StartedAt: time.Now().UTC().Add(-2 * time.Minute),
						EndedAt:   time.Now().UTC().Add(-2 * time.Minute),
					})
					if err != nil {
						t.Fatal(err)
					}
					recPath := filepath.Join(intentsDir, opened.ID+".json")
					if err := os.Remove(recPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, recPath); err != nil {
						t.Fatal(err)
					}
				}

				if os.Geteuid() != 0 {
					if err := os.Chmod(outsideTarget, 0o000); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(outsideTarget, 0o600) })
				}
				postsBefore := api.posts.Load()

				for _, confirmed := range []any{true, false, nil} {
					callArgs := maps.Clone(tc.args)
					if confirmed != nil {
						callArgs["confirmed"] = confirmed
					}
					body, text, isErr := callMCPTool(t, s, tc.tool, callArgs)
					if !isErr || body["status"] != "error" || body["reason"] != clierrors.CodeConfigInvalid || api.posts.Load() != postsBefore {
						t.Fatalf("%s/%s confirmed=%v: expected CONFIG_INVALID and 0 extra POSTs (before=%d after=%d), isErr=%v text=%s",
							tc.name, loc, confirmed, postsBefore, api.posts.Load(), isErr, text)
					}
				}

				if os.Geteuid() != 0 {
					if err := os.Chmod(outsideTarget, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				after, err := os.ReadFile(outsideTarget)
				if err != nil || !bytes.Equal(after, sentinel) {
					t.Fatalf("external target file modified: err=%v got=%q", err, after)
				}
			})
		}
	}
}
