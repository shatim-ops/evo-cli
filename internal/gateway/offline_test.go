// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

type blockedTransport struct{ calls atomic.Int64 }

func (b *blockedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	b.calls.Add(1)
	return nil, os.ErrPermission
}

func TestA02Offline(t *testing.T) {
	old, base, resolver := http.DefaultTransport, httpretry.DefaultBase, net.DefaultResolver
	guard := &blockedTransport{}
	var dns atomic.Int64
	http.DefaultTransport, httpretry.DefaultBase = guard, guard
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		dns.Add(1)
		return nil, os.ErrPermission
	}}
	t.Cleanup(func() {
		http.DefaultTransport, httpretry.DefaultBase, net.DefaultResolver = old, base, resolver
		if guard.calls.Load() != 0 || dns.Load() != 0 {
			t.Errorf("HTTP=%d DNS=%d", guard.calls.Load(), dns.Load())
		}
	})
	const marker = "never-return-this-canary"
	for _, ref := range []string{"EVO_MODULE_SAMPLE_TOKEN", "CLOUDRU_API_KEY", "EVOLUTION_KEY", "MCP_BEARER_TOKEN"} {
		t.Setenv(ref, marker)
	}
	b := sample(t)
	f := newFixture(t, b)
	first := f.valid(t)
	for _, raw := range [][]byte{[]byte("{"), change(t, b, "example-duty", marker+"\\u0000"), change(t, b, "EVO_MODULE_SAMPLE_TOKEN", "CLOUDRU_API_KEY"), change(t, b, "https:", "http:")} {
		g := f.replaceFile(t, raw)
		got, err := g.verify(g.sign(t, "first"))
		if err != nil || len(got.Modules) != 0 || len(got.Rejected) != 1 || strings.Contains(fmt.Sprint(got), marker) {
			t.Fatal("unsafe local refusal")
		}
	}
	f.commonFailure(t, []byte(marker), errSignature)
	t.Setenv("EVO_MODULE_SAMPLE_TOKEN", "")
	if got := f.valid(t); !reflect.DeepEqual(first, got) {
		t.Fatal("validation depends on environment")
	}
}

// Canaries alone cannot detect reading then discarding a secret. The
// verifier has no capability to look up credentials or open a connection.
// Keep the credential, storage and network adapters out of its dependency set.
func TestA02NoCredentialOrNetworkDependency(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil || len(paths) == 0 {
		t.Fatal("gateway sources missing")
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") || p == "adapter_transport.go" || p == "client.go" || p == "mount.go" || p == "token.go" || p == "store.go" || strings.HasPrefix(p, "store_") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			switch path {
			case "net", "net/http", "os", "syscall", "os/exec", "github.com/shatim-ops/evo-cli/internal/config", "github.com/shatim-ops/evo-cli/internal/auth", "github.com/shatim-ops/evo-cli/internal/engine", "github.com/shatim-ops/evo-cli/internal/httpretry":
				t.Errorf("%s: unexpected dependency %q", p, path)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				switch id.Name {
				case "EnvTokenSource", "FileTokenSource", "TokenSource", "SystemTrustRoot", "Getenv", "LookupEnv":
					t.Errorf("%s: I/O capability %s", p, id.Name)
				}
			}
			return true
		})
	}
}

// Even a partial caller-supplied namespace must not expose a reserved
// module. Reject it before grouping candidates so a valid peer survives.
func TestEmbeddedReservation(t *testing.T) {
	old, base := http.DefaultTransport, httpretry.DefaultBase
	guard := &blockedTransport{}
	http.DefaultTransport, httpretry.DefaultBase = guard, guard
	t.Cleanup(func() { http.DefaultTransport, httpretry.DefaultBase = old, base })
	for _, group := range embeddedGroups() {
		b := sample(t)
		byGroup := rename(t, b, group)
		for _, bad := range [][]byte{
			byGroup,
			change(t, byGroup, `"module": "`+group+`"`, `"module": "other"`),
			change(t, b, `"module": "sample"`, `"module": "`+group+`"`),
			change(t, b, `"module": "sample"`, `"module": "`+group+`_get"`),
		} {
			f := newFixture(t, bad, ledger(t))
			f.names = NewNamespace([]string{"vm_get"}, []string{"vm"})
			got, err := f.verify(f.sign(t, "first"))
			if err != nil || len(got.Rejected) != 1 || got.Rejected[0].Cause != errCollision || len(got.Modules) != 1 || got.Modules[0].Group != "ledger" {
				t.Fatalf("reserved namespace admitted or peer lost for %s: %d active, %v, %v", group, len(got.Modules), got.Rejected, err)
			}
		}
	}
	if guard.calls.Load() != 0 {
		t.Fatal("reserved endpoint contacted")
	}
}
