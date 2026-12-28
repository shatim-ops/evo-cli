// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"io"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
)

// The registry now consumes the gateway. The external test package supplies
// the real registry and server to tests that also need private gateway state.
type testHandler = func(context.Context, map[string]any) (string, bool)
type TestTool struct {
	Name, Group, Description, DescriptionRU, ShortRU string
	Mutating, UntrustedOutput                        bool
	ArgDescriptionsRU                                map[string]string
	Handler                                          testHandler
	CLI                                              struct{ Group, Verb string }
	Decl                                             struct {
		External, Embedded, Project bool
		ValidateArgs                func(map[string]any) error
		Op                          *ExternalOp
	}
}

type TestServer interface {
	RunContext(context.Context, io.Reader, io.Writer) error
	SetToolsets([]string) error
	SetReadOnly()
	ListTools() []MCPTool
}

type TestRegistry struct {
	Lookup      func(string) (TestTool, bool)
	Tools       func() []TestTool
	Groups      func() []string
	GroupCard   func(string) (string, bool)
	SetStateDir func(string)
	StateDir    func() string
	Server      func(string) TestServer
}

var NewTestRegistry func(func(map[string]any) (*engine.Engine, error), []ExternalOp) (*TestRegistry, error)

func testBuiltins(t *testing.T) *TestRegistry {
	t.Helper()
	r, err := NewTestRegistry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
