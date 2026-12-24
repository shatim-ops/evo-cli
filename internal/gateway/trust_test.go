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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Resign a change to the fixture without first passing it through any
// production parser. This includes malformed JSON and arbitrary raw bytes.
func (f fixture) replaceFile(t *testing.T, b []byte) fixture {
	t.Helper()
	f.files = slices.Clone(f.files)
	f.index = change(t, f.index, fmt.Sprintf("%x", sha256.Sum256(f.files[0])), fmt.Sprintf("%x", sha256.Sum256(b)))
	f.files[0] = b
	return f
}

func (f fixture) commonFailure(t *testing.T, sig []byte, want error) {
	t.Helper()
	got, err := f.verify(sig)
	if err != want || !reflect.DeepEqual(got, Result{}) {
		t.Fatalf("common failure: got %v, %d admitted; want %v", err, len(got.Modules), want)
	}
}

func (f fixture) isolatedFailure(t *testing.T, want error) {
	t.Helper()
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Modules) != len(f.files)-1 || len(got.Rejected) != 1 || got.Rejected[0].Cause != want {
		t.Fatalf("got %v, %v, %d admitted; want isolated %v", err, got.Rejected, len(got.Modules), want)
	}
}

func TestA03SignatureAndRotation(t *testing.T) {
	f := newFixture(t, sample(t))
	sig := f.sign(t, "first")
	f.valid(t)
	f.commonFailure(t, nil, errSize)
	f.commonFailure(t, []byte("{}"), errSignature)
	f.commonFailure(t, change(t, sig, `"key_id"`, `"key_id":"first","key_id"`), errSignature)
	f.commonFailure(t, change(t, sig, `"signature"`, `"algorithm":"none","signature"`), errSignature)
	f.commonFailure(t, f.sign(t, "other"), errSignature)
	broken := ed25519.Sign(f.signing, f.index)
	broken[0] ^= 1
	f.commonFailure(t, encode(t, map[string]any{"key_id": "first", "signature": broken}), errSignature)
	g := f
	g.index = change(t, f.index, `"sequence":7`, `"sequence":8`)
	g.commonFailure(t, sig, errSignature)
	g.index = append(bytes.Clone(f.index), '\n')
	g.commonFailure(t, sig, errSignature)
	g.valid(t)
	g = f
	g.root = TrustRoot{}
	g.commonFailure(t, sig, errSignature)
	second := key(t)
	keys := map[string]ed25519.PrivateKey{"first": f.signing, "second": second}
	g.root = trusted(t, keys)
	g.valid(t)
	g.signing = second
	g.commonFailure(t, g.sign(t, "first"), errSignature)
	for _, revoked := range [][]string{nil, {"first"}} {
		if len(revoked) > 0 {
			delete(keys, "first")
		}
		g.root = trusted(t, keys, revoked...)
		result, err := g.verify(g.sign(t, "second"))
		if err != nil || len(result.Modules) != 1 || result.KeyID != "second" {
			t.Fatalf("rotation: %v", err)
		}
	}
	g.commonFailure(t, sig, errSignature)
	pub := base64.StdEncoding.EncodeToString(second.Public().(ed25519.PublicKey))
	entry := `{"key_id":"one","public_key":"` + pub + `"}`
	for _, doc := range []string{
		`{}`, `{"keys":[],"revoked":[]}`, `{"keys":[` + entry + `]}`, `{"keys":[` + entry + `],"revoked":["a","a"]}`,
		`{"keys":[` + entry + `,` + entry + `],"revoked":[]}`,
		`{"keys":[` + entry + `,` + strings.Replace(entry, "one", "two", 1) + `],"revoked":["one"]}`,
		`{"keys":[{"key_id":"first","public_key":"AQ=="}],"revoked":[]}`,
		`{"keys":[` + entry + `],"revoked":[],"trusted":true}`,
	} {
		if _, err := parseRoot([]byte(doc)); err != errRoot {
			t.Error("accepted invalid trust store")
		}
	}
}

func TestA03Index(t *testing.T) {
	f := newFixture(t, sample(t))
	for _, tc := range []struct {
		name, from, to string
		want           error
	}{
		{"index version", `"index_version":"1"`, `"index_version":"2"`, errIndex},
		{"missing sequence", `,"sequence":7`, "", errIndex},
		{"zero", `"sequence":7`, `"sequence":0`, errIndex},
		{"negative", `"sequence":7`, `"sequence":-1`, errIndex},
		{"fraction", `"sequence":7`, `"sequence":1.5`, errIndex},
		{"overflow", `"sequence":7`, `"sequence":18446744073709551616`, errIndex},
		{"duplicate", `"sequence":7`, `"sequence":7,"se\u0071uence":7`, errIndex},
		{"null", `"sequence":7`, `"sequence":null`, errIndex},
		{"future", "01T00:00:00Z", "01T00:00:01Z", errTime},
		{"expired", "02T00:00:00Z", "01T00:00:00Z", errTime},
		{"zone", "01T00:00:00Z", "01T00:00:00+01:00", errTime},
		{"bad time", "01T00:00:00Z", "01T0:00:00Z", errTime},
		{"lifetime", "02T00:00:00Z", "02T00:00:01Z", errTime},
		{"bypass", `"entries":`, `"trusted":true,"entries":`, errIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := f
			g.index = change(t, f.index, tc.from, tc.to)
			g.commonFailure(t, g.sign(t, "first"), tc.want)
		})
	}
	var doc map[string]any
	if err := json.Unmarshal(f.index, &doc); err != nil {
		t.Fatal(err)
	}
	e := doc["entries"].([]any)[0]
	for _, entries := range [][]any{{}, {e, e}} {
		doc["entries"] = entries
		f.index = encode(t, doc)
		f.commonFailure(t, f.sign(t, "first"), errIndex)
	}
}

func TestA03Boundaries(t *testing.T) {
	f := newFixture(t, sample(t))
	for _, tc := range []struct {
		version string
		ok      bool
	}{
		{"1.10.99", false}, {"1.11.0-rc.1", true}, {"1.11.0", true}, {"v1.11.0+build", true}, {"1.11.10", true}, {"1.12.0-rc.1", false}, {"1.12.0", false}, {"1.13.0", false}, {"1.11", false}, {"1.11.00", false}, {"dev", false},
	} {
		got, err := f.root.Verify(bytes.NewReader(f.index), bytes.NewReader(f.sign(t, "first")), []io.Reader{bytes.NewReader(f.files[0])}, tc.version, now, f.names)
		if (err == nil && len(got.Modules) == 1) != tc.ok {
			t.Errorf("core %q: %v", tc.version, err)
		}
	}
	for _, d := range []time.Duration{-1, 0, 24*time.Hour - 1, 24 * time.Hour} {
		_, _, err := f.root.authenticate(f.index, f.sign(t, "first"), now.Add(d))
		if (err == nil) != (d >= 0 && d < 24*time.Hour) {
			t.Errorf("time %v: %v", d, err)
		}
	}
	for _, tc := range [][2]string{{"sample.invalid", "other.invalid"}, {"SAMPLE_TOKEN", "OTHER_TOKEN"}, {"1.2.0", "1.2.1"}, {`"module":"sample"`, `"module":"other"`}} {
		g := f
		g.index = change(t, f.index, tc[0], tc[1])
		g.isolatedFailure(t, errBinding)
	}
	f.index = change(t, f.index, "1.11.0", "1.11.1")
	f.isolatedFailure(t, errCore)
}

func TestA03ExactManifestBytes(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b, rename(t, b, "widget"))
	for _, file := range [][]byte{bytes.TrimSuffix(b, []byte("\n")), change(t, b, "record", "recOrd"), nil} {
		g := f
		g.files = [][]byte{file, f.files[1]}
		got, err := g.verify(g.sign(t, "first"))
		if err != nil || len(got.Modules) != 1 || got.Modules[0].Module != "widget" || len(got.Rejected) == 0 {
			t.Fatal("unbound bytes affected other module")
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(b))
	f.index = change(t, f.index, hash, strings.Repeat("0", 64))
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Modules) != 1 || got.Modules[0].Module != "widget" {
		t.Fatal("wrong manifest digest")
	}
}

func pad(b []byte, n int) []byte {
	return append(bytes.Clone(b), bytes.Repeat([]byte(" "), n-len(b))...)
}

func TestA03Limits(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b)
	for _, n := range []int{-1, 0, 1} {
		g := f.replaceFile(t, pad(b, maxManifestBytes+n))
		if n <= 0 {
			g.valid(t)
		} else {
			got, err := g.verify(g.sign(t, "first"))
			if err != nil || len(got.Modules) != 0 || got.Rejected[0].Cause != errSize {
				t.Fatal("oversized manifest")
			}
		}
		g = f
		g.index = pad(f.index, maxIndexBytes+n)
		if n <= 0 {
			g.valid(t)
		} else {
			g.commonFailure(t, g.sign(t, "first"), errSize)
		}
		sig := pad(f.sign(t, "first"), maxSignatureBytes+n)
		got, err := f.verify(sig)
		if (err == nil && len(got.Modules) == 1) != (n <= 0) {
			t.Errorf("signature limit %d: %v", n, err)
		}
	}
	for _, n := range []int{0, maxModules - 1, maxModules, maxModules + 1} {
		files := make([][]byte, n)
		for i := range files {
			files[i] = rename(t, b, fmt.Sprintf("example%d", i))
		}
		if n == 0 || n > maxModules {
			g := f
			g.files = files
			g.commonFailure(t, g.sign(t, "first"), errCatalog)
		} else {
			newFixture(t, files...).valid(t)
		}
	}
	for _, limit := range []int{maxRootBytes, maxSignatureBytes, maxIndexBytes, maxManifestBytes} {
		r := bytes.NewReader(make([]byte, limit+20))
		if _, err := readDocument(r, int64(limit)); err != errSize || r.Len() != 19 {
			t.Fatal("read beyond overflow byte")
		}
	}
}

func TestIndexEntryIsolation(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b, rename(t, b, "other"))
	for _, tc := range []struct {
		from, to string
		want     error
	}{
		{`"contract":"1.0"`, `"contract":"2.0","future":{"flag":true}`, errContract},
		{`"contract":"1.0"`, `"contract":"1.7"`, errContract},
		{"1.11.0", "1.11.1", errCore},
		{"1.11.0", "1.13.0", errCore},
		{"1.12.0", "1.11.0", errCore},
		{"1.12.0", "1.12", errCore},
		{strings.Repeat("a", 64), "bad", errEntry},
		{`"contract":`, `"h9_basis":"text","contract":`, errEntry},
	} {
		g := f
		g.index = change(t, f.index, tc.from, tc.to)
		if tc.want != errEntry {
			g.index = change(t, g.index, `"version":"1.2.0"`, `"version":null`)
		}
		got, err := g.verify(g.sign(t, "first"))
		if err != nil || len(got.Modules) != 1 || got.Modules[0].Module != "other" || len(got.Rejected) != 1 ||
			got.Rejected[0] != (Rejection{Module: "sample", FileIndex: 1, Cause: tc.want}) {
			t.Errorf("entry %q: %v, %v", tc.to, err, got.Rejected)
		}
	}
	for _, bounds := range [][2]string{
		{`"contract":"1.0"`, `"contract":"2.0"`},
		{`"max_core_exclusive":"1.12.0","min_core":"1.11.0"`, `"min_core":"1.12.0","max_core_exclusive":"1.13.0"`},
	} {
		g := f
		g.index = change(t, change(t, f.index, bounds[0], bounds[1]), `"module":"sample"`, `"module":"other"`)
		got, err := g.verify(g.sign(t, "first"))
		if err != nil || len(got.Modules) != 1 || got.Modules[0].Module != "other" || len(got.Rejected) != 1 {
			t.Fatalf("cross-line catalog: %v %v", err, got.Rejected)
		}
		g.index = change(t, g.index, fmt.Sprintf("%x", sha256.Sum256(f.files[1])), fmt.Sprintf("%x", sha256.Sum256(b)))
		g.commonFailure(t, g.sign(t, "first"), errIndex)
	}
}

func TestIndexEntryWithUnusableHash(t *testing.T) {
	b := sample(t)
	f := newFixture(t, b, rename(t, b, "other"))
	hash := fmt.Sprintf("%x", sha256.Sum256(b))
	for _, bad := range []string{hash[1:], strings.ToUpper(hash)} {
		g := f
		g.index = change(t, f.index, hash, bad)
		for _, want := range []error{errEntry, errContract} {
			if want == errContract {
				g.index = change(t, g.index, `"contract":"1.0"`, `"contract":"2.0"`)
			}
			got, err := g.verify(g.sign(t, "first"))
			if err != nil || len(got.Modules) != 1 || got.Modules[0].Module != "other" || len(got.Rejected) != 2 ||
				got.Rejected[0] != (Rejection{FileIndex: 1, Cause: errBinding}) || got.Rejected[1] != (Rejection{Module: "sample", Cause: want}) {
				t.Fatalf("unbound entry: %v, %v", err, got.Rejected)
			}
		}
	}
}

func TestRejectionFileIndex(t *testing.T) {
	f := newFixture(t, sample(t))
	f.files = append(f.files, []byte("unsigned"), nil, []byte("extra"))
	got, err := f.verify(f.sign(t, "first"))
	if err != nil || len(got.Modules) != 1 || len(got.Rejected) != 3 {
		t.Fatalf("file rejection: %v %v", err, got.Rejected)
	}
	var unbound []int
	for _, r := range got.Rejected {
		if r.Module != "" {
			t.Fatalf("unverified name: %+v", r)
		}
		if r.Cause == errBinding {
			unbound = append(unbound, r.FileIndex)
		} else if r.Cause != errSize || r.FileIndex != 3 {
			t.Fatalf("unidentified file: %+v", r)
		}
	}
	if !slices.Equal(unbound, []int{2, 4}) {
		t.Fatalf("binding refusals out of order: %v", unbound)
	}
}

func TestRevokedKeyFingerprint(t *testing.T) {
	pub := key(t).Public().(ed25519.PublicKey)
	fp := fmt.Sprintf("%x", sha256.Sum256(pub))
	doc := map[string]any{"keys": []map[string]any{{"key_id": "renamed", "public_key": pub}}, "revoked": []string{"old"}}
	for _, revoked := range [][]string{{fp}, {"bad"}, {strings.Repeat("0", 64), strings.Repeat("0", 64)}} {
		doc["revoked_fingerprints"] = revoked
		if _, err := parseRoot(encode(t, doc)); err != errRoot {
			t.Fatal("accepted revoked key or malformed fingerprint")
		}
	}
	doc["revoked_fingerprints"] = []string{strings.Repeat("0", 64)}
	if _, err := parseRoot(encode(t, doc)); err != nil {
		t.Fatal(err)
	}
	doc["revoked"] = []string{"renamed"}
	if _, err := parseRoot(encode(t, doc)); err != errRoot {
		t.Fatal("revoked key still installed")
	}
}
