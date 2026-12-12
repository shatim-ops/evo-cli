// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"encoding/base64"
	"encoding/binary"
	"math/big"
	"sort"
	"strings"

	"golang.org/x/crypto/ssh"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// SSHKeyAlgoDSA is the RFC 4253 / OpenSSH protocol identifier for the removed
// legacy DSA key algorithm ("ssh-dss").
const SSHKeyAlgoDSA = "ssh-dss"

// IsUnsupportedDSAKey reports whether line is a well-formed OpenSSH public key
// line using the removed legacy DSA algorithm ("ssh-dss"). When allowOptions is
// true, leading authorized_keys options (parsed quote-aware, matching
// ssh.ParseAuthorizedKey) are skipped before inspecting the key type and blob.
func IsUnsupportedDSAKey(line string, allowOptions bool) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") || strings.ContainsAny(s, "\r\n\x00") {
		return false
	}
	if isDSATypeAndBlob(s) {
		return true
	}
	if !allowOptions {
		return false
	}
	rest, ok := skipAuthorizedKeysOptions(s)
	if !ok {
		return false
	}
	return isDSATypeAndBlob(rest)
}

// ContainsUnsupportedDSAKey reports whether s contains any non-empty,
// non-comment line that is a well-formed OpenSSH public key using the removed
// legacy DSA algorithm ("ssh-dss"). When allowOptions is true, leading
// authorized_keys options are skipped on each line before checking the key.
func ContainsUnsupportedDSAKey(s string, allowOptions bool) bool {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if IsUnsupportedDSAKey(trimmed, allowOptions) {
			return true
		}
	}
	return false
}

// LooksLikeSSHPublicKey reports whether s (or any non-empty, non-comment line
// within it) looks like an OpenSSH public key entry, including legacy ssh-dss
// (DSA) or malformed/non-canonical keys, with or without leading
// authorized_keys options.
func LooksLikeSSHPublicKey(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if hasSSHKeyAlgoPrefix(trimmed) {
			return true
		}
		if rest, ok := skipAuthorizedKeysOptions(trimmed); ok && hasSSHKeyAlgoPrefix(rest) {
			return true
		}
	}
	return false
}

// ErrUnsupportedDSAMetadataField builds the CONFIG_INVALID error for an image
// metadata field carrying an unsupported ssh-dss (DSA) public key.
func ErrUnsupportedDSAMetadataField(fieldName string) error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.Tf("image metadata field %q uses unsupported SSH key algorithm ssh-dss (DSA)", "поле метаданных образа %q использует неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)", fieldName),
		i18n.Tf("DSA (ssh-dss) keys are no longer supported. Generate an Ed25519 key (ssh-keygen -t ed25519) or set image_metadata.%[1]s (evo vm create: --meta %[1]s=…) to an RSA, ECDSA, or FIDO/SK OpenSSH .pub key.",
			"Ключи DSA (ssh-dss) больше не поддерживаются. Создайте ключ Ed25519 (ssh-keygen -t ed25519) или передайте в image_metadata.%[1]s (evo vm create: --meta %[1]s=…) публичный ключ RSA, ECDSA или FIDO/SK из файла .pub.", fieldName))
}

// ErrInvalidMetadataPublicKey builds the CONFIG_INVALID error for an image
// metadata key field carrying an invalid or malformed public SSH key value.
func ErrInvalidMetadataPublicKey(fieldName string) error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.Tf("image metadata field %q requires a public SSH key", "полю метаданных образа %q нужен публичный SSH-ключ", fieldName),
		i18n.Tf("Set image_metadata.%[1]s (evo vm create: --meta %[1]s=…) to one OpenSSH .pub key (standard authorized_keys options are allowed; Ed25519, RSA, ECDSA, or FIDO/SK; DSA/ssh-dss is not supported).",
			"Передайте в image_metadata.%[1]s (evo vm create: --meta %[1]s=…) один публичный ключ OpenSSH из файла .pub (допустимы стандартные опции authorized_keys; поддерживаются Ed25519, RSA, ECDSA или FIDO/SK; DSA/ssh-dss не поддерживается).", fieldName))
}

// Standard OpenSSH authorized_keys options per sshd(8) (case-insensitive names).
var (
	authorizedKeysFlagOptions = map[string]struct{}{
		"agent-forwarding":    {},
		"cert-authority":      {},
		"no-agent-forwarding": {},
		"no-port-forwarding":  {},
		"no-pty":              {},
		"no-touch-required":   {},
		"no-user-rc":          {},
		"no-x11-forwarding":   {},
		"port-forwarding":     {},
		"pty":                 {},
		"restrict":            {},
		"user-rc":             {},
		"verify-required":     {},
		"x11-forwarding":      {},
	}
	authorizedKeysValueOptions = map[string]struct{}{
		"command":      {},
		"environment":  {},
		"expiry-time":  {},
		"from":         {},
		"permitlisten": {},
		"permitopen":   {},
		"principals":   {},
		"tunnel":       {},
	}
)

// ParseOwnerPublicKeyLine validates a single-line OpenSSH public key entry
// (plain or with standard OpenSSH sshd(8) authorized_keys options), rejecting
// empty values, multiline input, CR/NUL bytes, OpenSSH certificates, unknown or
// malformed options, and unsupported/invalid keys (including legacy ssh-dss).
// On success it returns the trimmed entry verbatim (preserving any
// authorized_keys options and trailing comment) and true.
func ParseOwnerPublicKeyLine(raw string) (string, bool) {
	key := strings.TrimSpace(raw)
	if key == "" || strings.ContainsAny(key, "\r\n\x00") {
		return "", false
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return "", false
	}
	if _, cert := pub.(*ssh.Certificate); cert {
		return "", false
	}
	// If the leading token is not the key type itself, ssh.ParseAuthorizedKey
	// parsed a leading options field; validate every option name and syntax
	// against OpenSSH sshd(8) rules.
	if tok, _, _ := cutASCIIWhitespace(key); tok != pub.Type() {
		rawOpts, ok := splitAuthorizedKeysOptionsField(key)
		if !ok || len(rawOpts) == 0 {
			return "", false
		}
		for _, opt := range rawOpts {
			if !validAuthorizedKeysOption(opt) {
				return "", false
			}
		}
	}
	return key, true
}

// ValidateAuthorizedKeysMetadataField validates a single-line or multiline
// OpenSSH authorized_keys value for Compose image_metadata key fields.
// Standard CRLF line endings, blank lines, and '#' comment lines are allowed;
// every active line is validated with ParseOwnerPublicKeyLine (rejecting
// ssh-dss/DSA, malformed lines, internal CR/NUL bytes, certificates, and
// unknown or malformed authorized_keys options). At least one active valid key
// line must be present. Callers preserve the original value verbatim on success.
func ValidateAuthorizedKeysMetadataField(fieldName, raw string) error {
	if ContainsUnsupportedDSAKey(raw, true) {
		return ErrUnsupportedDSAMetadataField(fieldName)
	}
	active := 0
	for _, line := range strings.Split(raw, "\n") {
		rawLine := strings.TrimSuffix(line, "\r")
		if strings.ContainsAny(rawLine, "\r\x00") {
			return ErrInvalidMetadataPublicKey(fieldName)
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if _, ok := ParseOwnerPublicKeyLine(trimmed); !ok {
			return ErrInvalidMetadataPublicKey(fieldName)
		}
		active++
	}
	if active == 0 {
		return ErrInvalidMetadataPublicKey(fieldName)
	}
	return nil
}

// FirstUnsupportedDSAKeyLine scans content line by line (1-based) and returns
// the line number of the first non-empty, non-comment line that is a
// well-formed legacy ssh-dss (DSA) public key (plain or with authorized_keys
// options), or 0 if none is found.
func FirstUnsupportedDSAKeyLine(content string) int {
	for i, line := range strings.Split(content, "\n") {
		rawLine := strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if IsUnsupportedDSAKey(trimmed, true) {
			return i + 1
		}
	}
	return 0
}

// ErrUnsupportedDSAUserKeysFile builds the CONFIG_INVALID error when a local
// user authorized_keys file contains an active legacy ssh-dss (DSA) key.
func ErrUnsupportedDSAUserKeysFile(relPath string, line int) error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.Tf("%s line %d uses unsupported SSH key algorithm ssh-dss (DSA)",
			"файл %s (строка %d) содержит неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)", relPath, line),
		i18n.Tf("DSA (ssh-dss) keys are no longer supported. Replace the ssh-dss entry in %s with an Ed25519 (ssh-keygen -t ed25519), RSA, ECDSA, or FIDO/SK OpenSSH .pub key.",
			"Ключи DSA (ssh-dss) больше не поддерживаются. Замените строку ssh-dss в %s на публичный ключ Ed25519 (ssh-keygen -t ed25519), RSA, ECDSA или FIDO/SK из файла .pub.", relPath))
}

// RejectUnsupportedDSAValues checks explicit image_metadata values in sorted
// key order and rejects any ssh-dss (DSA) key (with or without authorized_keys
// options) with CONFIG_INVALID.
func RejectUnsupportedDSAValues(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if ContainsUnsupportedDSAKey(values[k], true) {
			return ErrUnsupportedDSAMetadataField(k)
		}
	}
	return nil
}

func errEmptyMetadataKeyField(fieldName string) error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("image metadata field %q: empty value", "поле метаданных образа %q: пустое значение", fieldName),
		i18n.T("Give a non-empty value or drop the field. The fields of an image: evo image get <image>.",
			"Задайте непустое значение или уберите поле. Поля образа: evo image get <образ>."))
}

// ValidateEarlyKeyMetadataFields validates explicit image_metadata entries for
// well-known public SSH key field names (public_key, ssh_key, ssh_public_key)
// locally before any network calls (0 HTTP) for single-key paths (vm create /
// provision, deploy plan / deploy_plan). Empty values return USAGE (matching
// FillMetadata); ssh-dss (DSA) keys and invalid/malformed keys return
// CONFIG_INVALID without echoing raw key text. Standard OpenSSH sshd(8)
// authorized_keys options on modern keys (Ed25519, RSA, ECDSA, FIDO/SK) remain
// accepted.
func ValidateEarlyKeyMetadataFields(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		if IsKeyMetadataFieldName(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := values[k]
		if strings.TrimSpace(v) == "" {
			return errEmptyMetadataKeyField(k)
		}
		if _, ok := ParseOwnerPublicKeyLine(v); !ok {
			if ContainsUnsupportedDSAKey(v, true) {
				return ErrUnsupportedDSAMetadataField(k)
			}
			return ErrInvalidMetadataPublicKey(k)
		}
	}
	return nil
}

// ValidateEarlyAuthorizedKeysMetadataFields validates explicit image_metadata
// entries for well-known public SSH key field names locally before any network
// calls (0 HTTP) for Compose deploy paths (.evo.yaml), where single-line or
// multiline authorized_keys values (with blank lines and '#' comments) are
// supported. Empty values return USAGE (which callers convert via
// inProjectFile); ssh-dss (DSA) keys and malformed entries return
// CONFIG_INVALID.
func ValidateEarlyAuthorizedKeysMetadataFields(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		if IsKeyMetadataFieldName(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := values[k]
		if strings.TrimSpace(v) == "" {
			return errEmptyMetadataKeyField(k)
		}
		if err := ValidateAuthorizedKeysMetadataField(k, v); err != nil {
			return err
		}
	}
	return nil
}

func skipAuthorizedKeysOptions(s string) (string, bool) {
	inQuote := false
	i := 0
	for i < len(s) {
		b := s[i]
		if !inQuote && (b == ' ' || b == '\t') {
			break
		}
		if b == '"' && (i == 0 || s[i-1] != '\\') {
			inQuote = !inQuote
		}
		i++
	}
	if inQuote || i >= len(s) {
		return "", false
	}
	rest := strings.TrimLeft(s[i:], " \t")
	if rest == "" {
		return "", false
	}
	return rest, true
}

func splitAuthorizedKeysOptionsField(s string) ([]string, bool) {
	var opts []string
	inQuote := false
	escaped := false
	start := 0
	i := 0
	for i < len(s) {
		b := s[i]
		if inQuote {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				inQuote = false
			}
			i++
			continue
		}
		if b == ' ' || b == '\t' {
			break
		}
		if b == '"' {
			inQuote = true
			i++
			continue
		}
		if b == ',' {
			if i == start {
				return nil, false
			}
			opts = append(opts, s[start:i])
			start = i + 1
		}
		i++
	}
	if inQuote || i == start || i >= len(s) {
		return nil, false
	}
	opts = append(opts, s[start:i])
	return opts, true
}

func validAuthorizedKeysOption(opt string) bool {
	if opt == "" {
		return false
	}
	eq := strings.IndexByte(opt, '=')
	if eq < 0 {
		_, ok := authorizedKeysFlagOptions[strings.ToLower(opt)]
		return ok
	}
	name := strings.ToLower(opt[:eq])
	if _, ok := authorizedKeysValueOptions[name]; !ok {
		return false
	}
	val := opt[eq+1:]
	if len(val) < 2 || val[0] != '"' || val[len(val)-1] != '"' {
		return false
	}
	escaped := false
	for i := 1; i < len(val)-1; i++ {
		if escaped {
			escaped = false
			continue
		}
		switch val[i] {
		case '\\':
			escaped = true
		case '"':
			return false
		}
	}
	return !escaped
}

func hasSSHKeyAlgoPrefix(s string) bool {
	tok, rest, ok := cutASCIIWhitespace(s)
	if !isKnownSSHKeyAlgo(tok) {
		return false
	}
	return (ok && rest != "") || tok == SSHKeyAlgoDSA
}

func isKnownSSHKeyAlgo(tok string) bool {
	switch tok {
	case SSHKeyAlgoDSA,
		"ssh-ed25519",
		"ssh-rsa",
		"ecdsa-sha2-nistp256",
		"ecdsa-sha2-nistp384",
		"ecdsa-sha2-nistp521",
		"sk-ssh-ed25519@openssh.com",
		"sk-ecdsa-sha2-nistp256@openssh.com":
		return true
	}
	return strings.HasSuffix(tok, "-cert-v01@openssh.com")
}

func isDSATypeAndBlob(s string) bool {
	keyType, rest, ok := cutASCIIWhitespace(s)
	if !ok || keyType != SSHKeyAlgoDSA {
		return false
	}
	blobField, _, _ := cutASCIIWhitespace(rest)
	if blobField == "" {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(blobField)
	if err != nil {
		return false
	}
	// RFC 4253 §6.6 + FIPS 186-2 (matching golang.org/x/crypto/ssh <= v0.58.0):
	// string "ssh-dss" followed by 4 canonical positive mpints (p, q, g, y)
	// with 1024-bit P, 160-bit Q, and 0 < G, Y < P.
	algo, tail, ok := readSSHString(raw)
	if !ok || string(algo) != SSHKeyAlgoDSA {
		return false
	}
	p, tail, ok := readPositiveMPInt(tail)
	if !ok || p.BitLen() != 1024 {
		return false
	}
	q, tail, ok := readPositiveMPInt(tail)
	if !ok || q.BitLen() != 160 {
		return false
	}
	g, tail, ok := readPositiveMPInt(tail)
	if !ok || g.Cmp(p) >= 0 {
		return false
	}
	y, tail, ok := readPositiveMPInt(tail)
	if !ok || y.Cmp(p) >= 0 {
		return false
	}
	return len(tail) == 0
}

// readPositiveMPInt reads a canonical positive SSH mpint (RFC 4251 §5).
// It rejects empty (zero), negative (MSB set), non-canonical zero ([0x00]),
// and unnecessary leading zero bytes ([0x00, b] where b&0x80 == 0).
func readPositiveMPInt(in []byte) (*big.Int, []byte, bool) {
	val, rest, ok := readSSHString(in)
	if !ok || len(val) == 0 || val[0]&0x80 != 0 {
		return nil, nil, false
	}
	if val[0] == 0 && (len(val) == 1 || val[1]&0x80 == 0) {
		return nil, nil, false
	}
	n := new(big.Int).SetBytes(val)
	if n.Sign() <= 0 {
		return nil, nil, false
	}
	return n, rest, true
}

func cutASCIIWhitespace(s string) (head, tail string, ok bool) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], strings.TrimLeft(s[i:], " \t"), true
}

func readSSHString(in []byte) (val, rest []byte, ok bool) {
	if len(in) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(in[:4])
	in = in[4:]
	if uint64(n) > uint64(len(in)) {
		return nil, nil, false
	}
	return in[:n], in[n:], true
}
