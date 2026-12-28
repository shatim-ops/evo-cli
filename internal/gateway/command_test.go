// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway_test

import (
	"os"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Use the real entry point, including signal handling and os.Exit. Only the
// test binary contains the fixture loader, signing root and loopback dialer.
func TestLedgerCommand(t *testing.T) {
	if os.Getenv("LEDGER_CHILD") != "1" || len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	gateway.ConfigureLedgerCommand(t)
	os.Args = append([]string{"evo"}, os.Args[3:]...)
	cli.Main("1.11.0", "", "")
}

func TestMain(m *testing.M) {
	gateway.NewTestRegistry = func(factory func(map[string]any) (*engine.Engine, error), ops []gateway.ExternalOp) (*gateway.TestRegistry, error) {
		r, err := tools.NewWithExternal(factory, ops)
		if err != nil {
			return nil, err
		}
		view := func(t tools.Tool) gateway.TestTool {
			v := gateway.TestTool{Name: t.Name, Group: t.Group, Description: t.Description, DescriptionRU: t.DescriptionRU, ShortRU: t.ShortRU,
				Mutating: t.Mutating, UntrustedOutput: t.UntrustedOutput, ArgDescriptionsRU: t.ArgDescriptionsRU, Handler: t.Handler}
			v.CLI.Group, v.CLI.Verb = t.CLI.Group, t.CLI.Verb
			v.Decl.External, v.Decl.Embedded, v.Decl.Project = t.Decl.External, t.Decl.Embedded, t.Decl.Project
			v.Decl.ValidateArgs, v.Decl.Op = t.Decl.ValidateArgs, t.Decl.Op
			return v
		}
		return &gateway.TestRegistry{
			Lookup: func(name string) (gateway.TestTool, bool) { t, ok := r.Lookup(name); return view(t), ok },
			Tools: func() []gateway.TestTool {
				tools := r.Tools()
				out := make([]gateway.TestTool, len(tools))
				for i, t := range tools {
					out[i] = view(t)
				}
				return out
			},
			SetStateDir: r.SetStateDir, StateDir: r.StateDir, Groups: r.Groups, GroupCard: r.GroupCard,
			Server: func(version string) gateway.TestServer { return mcp.NewWithRegistry(r, version) },
		}, nil
	}
	os.Exit(m.Run())
}
