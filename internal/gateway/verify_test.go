// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

const (
	core    = "1.11.0"
	project = "00000000-0000-4000-8000-000000000001"
	object  = "00000000-0000-4000-8000-000000000002"
)

var now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func sample(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/sample.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func change(t *testing.T, b []byte, from, to string) []byte {
	t.Helper()
	if !bytes.Contains(b, []byte(from)) {
		t.Fatalf("fixture missing %q", from)
	}
	return bytes.Replace(b, []byte(from), []byte(to), 1)
}

func rename(t *testing.T, b []byte, group string) []byte {
	t.Helper()
	b = bytes.ReplaceAll(b, []byte("sample"), []byte(group))
	return change(t, b, "SAMPLE", strings.ToUpper(group))
}

type fixture struct {
	root    TrustRoot
	signing ed25519.PrivateKey
	names   Namespace
	index   []byte
	files   [][]byte
}

func key(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func trusted(t *testing.T, keys map[string]ed25519.PrivateKey, revoked ...string) TrustRoot {
	t.Helper()
	pub := []map[string]string{}
	for id, k := range keys {
		pub = append(pub, map[string]string{"key_id": id, "public_key": base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey))})
	}
	root, err := parseRoot(encode(t, map[string]any{"keys": pub, "revoked": append([]string{}, revoked...)}))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func newFixture(t *testing.T, files ...[]byte) fixture {
	t.Helper()
	k := key(t)
	var names []string
	commands := []string{"configure", "cfg"}
	for _, tool := range tools.New(nil).Tools() {
		names = append(names, tool.Name)
		commands = append(commands, tool.Group, tool.CLI.Group)
		if tool.CLI.Group == "" {
			commands = append(commands, tool.CLI.Verb)
		}
	}
	f := fixture{trusted(t, map[string]ed25519.PrivateKey{"first": k}), k, NewNamespace(names, commands), nil, files}
	var entries []map[string]string
	for _, b := range files {
		var m struct{ Module, Version, Contract, Endpoint, Auth string }
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, map[string]string{"module": m.Module, "version": m.Version, "contract": m.Contract,
			"manifest_sha256": fmt.Sprintf("%x", sha256.Sum256(b)), "passport_sha256": strings.Repeat("a", 64),
			"min_core": "1.11.0", "max_core_exclusive": "1.12.0", "endpoint": m.Endpoint, "credential_ref": m.Auth})
	}
	f.index = encode(t, map[string]any{"index_version": "1", "sequence": 7, "issued_at": "2027-01-01T00:00:00Z", "expires_at": "2027-01-02T00:00:00Z", "entries": entries})
	return f
}

func (f fixture) sign(t *testing.T, id string) []byte {
	return encode(t, map[string]string{"key_id": id, "signature": base64.StdEncoding.EncodeToString(ed25519.Sign(f.signing, f.index))})
}

func (f fixture) verify(sig []byte) (Result, error) {
	var docs []io.Reader
	for _, b := range f.files {
		docs = append(docs, bytes.NewReader(b))
	}
	return f.root.Verify(bytes.NewReader(f.index), bytes.NewReader(sig), docs, core, now, f.names)
}

func (f fixture) valid(t *testing.T) Result {
	t.Helper()
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Rejected) != 0 || len(got.Modules) != len(f.files) {
		t.Fatalf("valid sample: %v, refused %v", err, got.Rejected)
	}
	return got
}

func TestA01SemanticSnapshot(t *testing.T) {
	a := sample(t)
	b := rename(t, a, "widget")
	f := newFixture(t, a, b)
	before := [][]byte{bytes.Clone(a), bytes.Clone(b), bytes.Clone(f.index)}
	first := f.valid(t)
	if first.Sequence != 7 || first.KeyID != "first" || first.Modules[0].PassportSHA256 != strings.Repeat("a", 64) {
		t.Fatal("lost signed metadata")
	}
	var obj map[string]any
	if err := json.Unmarshal(a, &obj); err != nil {
		t.Fatal(err)
	}
	g := newFixture(t, b, encode(t, obj))
	if !reflect.DeepEqual(first, g.valid(t)) {
		t.Fatal("order affected semantic snapshot")
	}
	slices.Reverse(f.files)
	next := f.valid(t)
	if !reflect.DeepEqual(first, next) || !bytes.Equal(a, before[0]) || !bytes.Equal(b, before[1]) || !bytes.Equal(f.index, before[2]) {
		t.Fatal("repeat changed inputs or output")
	}
	first.Modules[0].Tools[0].Fields[1].Enum[0] = "changed"
	if !reflect.DeepEqual(next, f.valid(t)) {
		t.Fatal("shared mutable state")
	}
}

func TestReservedCommands(t *testing.T) {
	names := NewNamespace([]string{"vm_get"}, []string{"vm"})
	for _, group := range []string{"login", "mcp", "version", "config", "tools", "intent"} {
		if !names.reserved[group] {
			t.Errorf("reserved %s", group)
		}
	}
}
