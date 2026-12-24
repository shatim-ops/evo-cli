// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/ed25519"
	"encoding/base64"
	"regexp"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"golang.org/x/mod/semver"
)

const (
	maxRootBytes      = 16 << 10
	maxSignatureBytes = 512
	maxIndexBytes     = 64 << 10
	maxModules        = 64
	maxManifestBytes  = 64 << 10
	maxLifetime       = 24 * time.Hour
)

var (
	errRoot      = i18n.Err("invalid gateway trust root", "недопустимый корень доверия шлюза")
	errSignature = i18n.Err("invalid admission signature or signing key", "недействительная подпись допуска или ключ издателя")
	errIndex     = i18n.Err("invalid admission index", "некорректный индекс допуска")
	errTime      = i18n.Err("admission index outside its validity period", "индекс допуска вне срока действия")
	errCore      = i18n.Err("incompatible gateway core version", "несовместимая версия ядра шлюза")
	keyID        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	digest       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	utc          = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
	fullVersion  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+`)
)

// TrustRoot can only be loaded from the system store. Its zero value
// accepts no signatures. Revoked key IDs may outlive their public keys.
type TrustRoot struct{ keys map[string]ed25519.PublicKey }

func parseRoot(b []byte) (TrustRoot, error) {
	var doc struct {
		Keys []struct {
			ID        string `json:"key_id"`
			PublicKey string `json:"public_key"`
		} `json:"keys"`
		Revoked []string `json:"revoked"`
	}
	if len(b) > maxRootBytes || decode(b, &doc) != nil || len(doc.Keys) == 0 || doc.Revoked == nil {
		return TrustRoot{}, errRoot
	}
	keys := map[string]ed25519.PublicKey{}
	seen := map[string]bool{}
	for _, k := range doc.Keys {
		pub, err := base64.StdEncoding.Strict().DecodeString(k.PublicKey)
		if err != nil || !keyID.MatchString(k.ID) || len(pub) != ed25519.PublicKeySize || keys[k.ID] != nil || seen[k.PublicKey] {
			return TrustRoot{}, errRoot
		}
		keys[k.ID] = pub
		seen[k.PublicKey] = true
	}
	revoked := map[string]bool{}
	for _, id := range doc.Revoked {
		if !keyID.MatchString(id) || revoked[id] {
			return TrustRoot{}, errRoot
		}
		revoked[id] = true
		delete(keys, id)
	}
	return TrustRoot{keys}, nil
}

type admissionIndex struct {
	Version   string  `json:"index_version"`
	Sequence  uint64  `json:"sequence"`
	Issued    string  `json:"issued_at"`
	Expires   string  `json:"expires_at"`
	Entries   []entry `json:"entries"`
	expiresAt time.Time
}

type entry struct {
	Module         string `json:"module"`
	Contract       string `json:"contract"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	PassportSHA256 string `json:"passport_sha256"`
	MinCore        string `json:"min_core"`
	MaxCore        string `json:"max_core_exclusive"`
	Endpoint       string `json:"endpoint"`
	CredentialRef  string `json:"credential_ref"`
}

// Only the detached signature is decoded before authentication. In
// particular, no reserialization or trimming precedes Verify.
func (root TrustRoot) authenticate(payload, signature []byte, now time.Time) (admissionIndex, string, error) {
	var sig struct {
		ID        string `json:"key_id"`
		Signature string `json:"signature"`
	}
	if decode(signature, &sig) != nil {
		return admissionIndex{}, "", errSignature
	}
	key := root.keys[sig.ID]
	raw, err := base64.StdEncoding.Strict().DecodeString(sig.Signature)
	if err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, payload, raw) {
		return admissionIndex{}, "", errSignature
	}
	var idx admissionIndex
	if decode(payload, &idx) != nil || idx.Version != "1" || idx.Sequence == 0 ||
		len(idx.Entries) == 0 || len(idx.Entries) > maxModules {
		return admissionIndex{}, "", errIndex
	}
	start, e1 := time.Parse(time.RFC3339Nano, idx.Issued)
	end, e2 := time.Parse(time.RFC3339Nano, idx.Expires)
	if !utc.MatchString(idx.Issued) || !utc.MatchString(idx.Expires) || e1 != nil || e2 != nil ||
		now.Before(start) || !now.Before(end) || end.Sub(start) > maxLifetime {
		return admissionIndex{}, "", errTime
	}
	idx.expiresAt = end
	modules, hashes := map[string]bool{}, map[string]bool{}
	for _, e := range idx.Entries {
		if !e.valid() || modules[e.Module] || hashes[e.ManifestSHA256] {
			return admissionIndex{}, "", errIndex
		}
		modules[e.Module] = true
		hashes[e.ManifestSHA256] = true
	}
	return idx, sig.ID, nil
}

func (e entry) valid() bool {
	return moduleName.MatchString(e.Module) && contract.MatchString(e.Contract) && validVersion(e.Version) &&
		digest.MatchString(e.ManifestSHA256) && digest.MatchString(e.PassportSHA256) &&
		validVersion(e.MinCore) && validVersion(e.MaxCore) && semver.Compare("v"+e.MinCore, "v"+e.MaxCore) < 0 &&
		validEndpoint(e.Endpoint) && tokenRef.MatchString(e.CredentialRef)
}

// Require all three components, including on prereleases. SemVer places
// 1.11.0-rc.2 before 1.11.0-rc.10 and both before 1.11.0.
func validVersion(v string) bool {
	return len(v) <= 64 && fullVersion.MatchString(v) && semver.IsValid("v"+v)
}

func (e entry) compatible(core string) bool {
	return semver.Compare("v"+e.MinCore, "v"+core) <= 0 && semver.Compare("v"+core, "v"+e.MaxCore) < 0
}
