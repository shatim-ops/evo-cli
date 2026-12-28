// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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
	errEntry     = i18n.Err("invalid admission entry", "некорректная запись допуска")
	errIndex     = i18n.Err("invalid admission index", "некорректный индекс допуска")
	errTime      = i18n.Err("admission index outside its validity period", "индекс допуска вне срока действия")
	errContract  = i18n.Err("unsupported gateway contract", "неподдерживаемая версия контракта шлюза")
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
		Revoked             []string `json:"revoked"`
		RevokedFingerprints []string `json:"revoked_fingerprints,omitempty"`
	}
	if len(b) > maxRootBytes || decode(b, &doc) != nil || len(doc.Keys) == 0 || doc.Revoked == nil {
		return TrustRoot{}, errRoot
	}
	keys := map[string]ed25519.PublicKey{}
	seen := map[[ed25519.PublicKeySize]byte]bool{}
	revokedKeys := map[string]bool{}
	for _, fp := range doc.RevokedFingerprints {
		if !digest.MatchString(fp) || revokedKeys[fp] {
			return TrustRoot{}, errRoot
		}
		revokedKeys[fp] = true
	}
	for _, k := range doc.Keys {
		pub, err := base64.StdEncoding.Strict().DecodeString(k.PublicKey)
		if err != nil || !keyID.MatchString(k.ID) || len(pub) != ed25519.PublicKeySize || keys[k.ID] != nil {
			return TrustRoot{}, errRoot
		}
		raw := [ed25519.PublicKeySize]byte(pub)
		fp := sha256.Sum256(pub)
		if seen[raw] || revokedKeys[hex.EncodeToString(fp[:])] {
			return TrustRoot{}, errRoot
		}
		seen[raw] = true
		keys[k.ID] = pub
	}
	revoked := map[string]bool{}
	for _, id := range doc.Revoked {
		if !keyID.MatchString(id) || revoked[id] || keys[id] != nil {
			return TrustRoot{}, errRoot
		}
		revoked[id] = true
	}
	return TrustRoot{keys}, nil
}

type admissionIndex struct {
	Version             string            `json:"index_version"`
	Sequence            uint64            `json:"sequence"`
	Issued              string            `json:"issued_at"`
	Expires             string            `json:"expires_at"`
	Entries             []json.RawMessage `json:"entries"`
	issuedAt, expiresAt time.Time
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
	rejection      error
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
	idx.issuedAt, idx.expiresAt = start, end
	return idx, sig.ID, nil
}

// Read only identity and compatibility fields before decoding this core's
// entry format. A newer contract can add fields or change their types.
func (idx admissionIndex) entries(core string) ([]entry, error) {
	modules, hashes := map[string]bool{}, map[string]bool{}
	entries := make([]entry, 0, len(idx.Entries))
	for _, raw := range idx.Entries {
		var fields map[string]json.RawMessage
		if decode(raw, &fields) != nil {
			return nil, errIndex
		}
		var e entry
		switch {
		case decode(fields["contract"], &e.Contract) != nil || (e.Contract != legacyContract && e.Contract != currentContract):
			e.rejection = errContract
		case decode(fields["min_core"], &e.MinCore) != nil || decode(fields["max_core_exclusive"], &e.MaxCore) != nil || !e.compatible(core) ||
			e.Contract == currentContract && semver.Compare("v"+fullVersion.FindString(e.MinCore), "v1.11.0") < 0:
			e.rejection = errCore
		}

		// A digest binds a file globally. A name only competes on this core.
		// Never expose malformed names or use invalid hashes to bind files.
		if decode(fields["module"], &e.Module) != nil || !moduleName.MatchString(e.Module) {
			e.Module = ""
		}
		if decode(fields["manifest_sha256"], &e.ManifestSHA256) != nil || !digest.MatchString(e.ManifestSHA256) {
			e.ManifestSHA256 = ""
		}
		if (e.rejection == nil && e.Module != "" && modules[e.Module]) || (e.ManifestSHA256 != "" && hashes[e.ManifestSHA256]) {
			return nil, errIndex
		}
		if e.rejection == nil {
			modules[e.Module] = true
		}
		hashes[e.ManifestSHA256] = true
		if e.rejection == nil && (e.Module == "" || e.ManifestSHA256 == "" || decode(raw, &e) != nil || !e.valid()) {
			e.rejection = errEntry
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func (e entry) valid() bool {
	return validVersion(e.Version) && digest.MatchString(e.PassportSHA256) &&
		validEndpoint(e.Endpoint) && tokenRef.MatchString(e.CredentialRef)
}

// Require all three components, including on prereleases.
func validVersion(v string) bool {
	return len(v) <= 64 && fullVersion.MatchString(v) && semver.IsValid("v"+v)
}

// Compatibility is by release line. Both bounds and the running core
// compare as major.minor.patch, so the next release's RC is already out.
func (e entry) compatible(core string) bool {
	if !validVersion(core) || !validVersion(e.MinCore) || !validVersion(e.MaxCore) {
		return false
	}
	release := func(v string) string { return "v" + fullVersion.FindString(v) }
	return semver.Compare(release(e.MinCore), release(core)) <= 0 && semver.Compare(release(core), release(e.MaxCore)) < 0
}
