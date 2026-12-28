// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package gateway admits signed catalogs offline and mounts verified module operations.
package gateway

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	errBinding = i18n.Err("module does not match admission", "модуль не соответствует допуску")
	errCatalog = i18n.Err("invalid gateway catalog", "некорректный каталог шлюза")
)

// Namespace snapshots reserved built-in tool prefixes, groups, root
// commands and aliases. The caller collects these names before mounting.
type Namespace struct{ reserved map[string]bool }

func NewNamespace(toolNames, commandNames []string) Namespace {
	if len(toolNames) == 0 || len(commandNames) == 0 {
		return Namespace{}
	}
	reserved := map[string]bool{"all": true, "help": true, "completion": true,
		"login": true, "mcp": true, "version": true, "config": true, "tools": true, "intent": true}
	for _, name := range toolNames {
		p, _, _ := strings.Cut(name, "_")
		reserved[strings.ToLower(p)] = true
	}
	for _, name := range commandNames {
		reserved[strings.ToLower(name)] = true
	}
	return Namespace{reserved}
}

// Result separates semantic data from file order and serialization.
// Rejected never contains raw input, credentials or unauthenticated names.
type Result struct {
	KeyID     string
	Sequence  uint64
	IssuedAt  time.Time
	ExpiresAt time.Time
	Modules   []Module
	Rejected  []Rejection
}

type Module struct {
	Manifest
	PassportSHA256 string
	ManifestSHA256 string
}

type Rejection struct {
	FileIndex int // 1-based position in files, or 0 for a missing file
	Module    string
	Cause     error
}

// Verify authenticates the common index first. Index failures return no
// snapshot. A missing, extra or invalid module cannot enable any tool.
// The caller supplies the current core version, UTC instant and built-ins.
func (root TrustRoot) Verify(index, signature io.Reader, files []io.Reader, core string, now time.Time, names Namespace) (Result, error) {
	if len(files) == 0 || len(files) > maxModules || names.reserved == nil {
		return Result{}, errCatalog
	}
	core = strings.TrimPrefix(core, "v")
	if !validVersion(core) {
		return Result{}, errCore
	}
	payload, err := readDocument(index, maxIndexBytes)
	if err != nil {
		return Result{}, err
	}
	sig, err := readDocument(signature, maxSignatureBytes)
	if err != nil {
		return Result{}, err
	}
	idx, id, err := root.authenticate(payload, sig, now)
	if err != nil {
		return Result{}, err
	}
	entries, err := idx.entries(core)
	if err != nil {
		return Result{}, err
	}
	result := Result{KeyID: id, Sequence: idx.Sequence, IssuedAt: idx.issuedAt, ExpiresAt: idx.expiresAt}
	result.checkFiles(entries, files, names)
	return result, nil
}

func (result *Result) checkFiles(entries []entry, files []io.Reader, names Namespace) {
	byHash := map[string]entry{}
	for _, e := range entries {
		byHash[e.ManifestSHA256] = e
	}
	// Count before admitting. Reordering two conflicting files must
	// never choose a winner, even if a third file conflicts too.
	groups := map[string]int{}
	seen := map[string]bool{}
	type candidate struct {
		Module
		index int
	}
	var candidates []candidate
	for i, r := range files {
		b, err := readDocument(r, maxManifestBytes)
		if err != nil {
			result.reject(i+1, "", err)
			continue
		}
		sum := sha256.Sum256(b)
		e, ok := byHash[hex.EncodeToString(sum[:])]
		if !ok {
			result.reject(i+1, "", errBinding)
			continue
		}
		seen[e.ManifestSHA256] = true
		m, err := e.verifyManifest(b)
		if err != nil {
			result.reject(i+1, e.Module, err)
			continue
		}
		if IsEmbedded(m.Group) || IsEmbedded(m.Module) || IsEmbeddedTool(m.Module) {
			result.reject(i+1, m.Module, errCollision)
			continue
		}
		groups[m.Group]++
		candidates = append(candidates, candidate{m, i + 1})
	}
	for _, e := range entries {
		if !seen[e.ManifestSHA256] {
			cause := e.rejection
			if cause == nil {
				cause = errBinding
			}
			result.reject(0, e.Module, cause)
		}
	}
	for _, c := range candidates {
		m := c.Module
		if names.reserved[m.Group] || groups[m.Group] > 1 {
			result.reject(c.index, m.Module, errCollision)
			continue
		}
		result.Modules = append(result.Modules, m)
	}
	slices.SortFunc(result.Modules, func(a, b Module) int { return strings.Compare(a.Module, b.Module) })
	slices.SortFunc(result.Rejected, func(a, b Rejection) int {
		if a.Module != b.Module {
			return strings.Compare(a.Module, b.Module)
		}
		return cmp.Or(strings.Compare(a.Cause.Error(), b.Cause.Error()), cmp.Compare(a.FileIndex, b.FileIndex))
	})
}

func (r *Result) reject(index int, name string, err error) {
	r.Rejected = append(r.Rejected, Rejection{FileIndex: index, Module: name, Cause: err})
}

func (e entry) verifyManifest(b []byte) (Module, error) {
	if e.rejection != nil {
		return Module{}, e.rejection
	}
	var m Manifest
	if err := decode(b, &m); err != nil {
		return Module{}, err
	}
	if err := m.validate(); err != nil {
		return Module{}, err
	}
	if m.Module != e.Module || m.Version != e.Version || m.Contract != e.Contract || m.Endpoint != e.Endpoint || m.Auth != e.CredentialRef {
		return Module{}, errBinding
	}
	mod := Module{Manifest: m, PassportSHA256: e.PassportSHA256}
	if m.Contract == currentContract {
		mod.ManifestSHA256 = e.ManifestSHA256
		for _, op := range mod.Tools {
			if err := mod.checkEntrySize(op); err != nil {
				return Module{}, err
			}
		}
	}
	return mod, nil
}
