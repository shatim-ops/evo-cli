// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secretsent

import (
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SecretField is a root of a credential field name, masked in tool results
// over HTTP without --allow-secret-export (H7) and in helm/kubectl output for
// values passed through set and values (#2465). The match ignores case and
// the word separators (KeySep): password, Password and PASSWORD are one
// root, as are private_key, private.key and privateKey.
type SecretField struct {
	// Name is the root, as docs/mcp.md names it.
	Name string
	// Exact: the key is the root itself and nothing more (token: not
	// next_page_token). Otherwise a key that contains the root anywhere
	// (new_password_confirm, passwords, private_key_2) is a credential,
	// unless NonSecretFields says it is not.
	Exact bool
	// Where says which results carry it, or why a cloud object might.
	Where string
}

// Fields are the credential field roots shared by HTTP redaction and kube
// output masking (a single shared list).
var Fields = []SecretField{
	{Name: "password", Where: "deploy_apply and provision (the generated VM password, shown once), passwords{step} of stack_apply and stack_status; users and clusters from pg_*, redis_*, kafka_* if the API sends them; image metadata (admin_password, linux_password)"},
	{Name: "passwd", Where: "the same, spelled passwd"},
	{Name: "secret", Where: "an access key's secret, a shared secret in a cloud object"},
	{Name: "client_secret", Where: "the OIDC client secret (mk8s token exchange)"},
	{Name: "secret_access_key", Where: "object storage (S3) keys in a cloud object"},
	{Name: "private_key", Where: "key material: privateKey / private_key of Certificate Manager, ssh_private_key"},
	{Name: "api_key", Where: "API keys in a cloud object"},
	{Name: "access_token", Where: "IAM / OIDC tokens (access_token, accessToken)"},
	{Name: "refresh_token", Where: "OIDC refresh tokens"},
	{Name: "id_token", Where: "OIDC ID tokens (the mk8s cluster token)"},
	{Name: "bearer_token", Where: "bearer tokens"},
	{Name: "token", Exact: true, Where: "a bearer token under its bare name (a kubeconfig user's token); page and verification tokens are not credentials"},
	{Name: "tls.key", Exact: true, Where: "the private key of a kubernetes.io/tls Secret's data; tls.crt is the certificate and stays"},
	{Name: "id_rsa", Exact: true, Where: "an SSH private key under the name of its file (the identity files ssh(1) reads by default) in a Secret's data or a cloud object; id_rsa.pub is the public key and stays"},
	{Name: "id_dsa", Exact: true, Where: "the same, for a DSA key"},
	{Name: "id_ecdsa", Exact: true, Where: "the same, for an ECDSA key"},
	{Name: "id_ecdsa_sk", Exact: true, Where: "the same, for an ECDSA security key"},
	{Name: "id_ed25519", Exact: true, Where: "the same, for an Ed25519 key"},
	{Name: "id_ed25519_sk", Exact: true, Where: "the same, for an Ed25519 security key"},
}

// NonSecretField is one entry of the closed list of keys that hold a root of
// Fields but not a credential.
type NonSecretField struct {
	// Name is the key or, with Suffix, the key's last words, as docs/mcp.md
	// names it ("_expires_at").
	Name string
	// Suffix: the key ends in these words, at a word boundary (a separator
	// of KeySep or a capital letter): password_expires_at and
	// passwordExpiresAt, not password_expires_at_raw and not
	// passwordexpiresat. Otherwise the whole key, compared without case and
	// separators.
	Suffix bool
	// Tools limits the entry to these tools' results; nil: every tool.
	// Container: the key is not a credential while it holds an object or a
	// list of objects (whose own keys are checked as usual); a string under
	// it is still masked.
	Tools     []string
	Container bool
	Why       string
}

// secretManagerTools answer Secret Manager metadata under "secret" and
// "secrets".
var secretManagerTools = []string{"secret_list", "secret_get", "secret_create", "secret_add_version", "secret_delete"}

// NonSecretFields is the closed list of exceptions.
var NonSecretFields = []NonSecretField{
	{Name: "_id", Suffix: true, Why: "an identifier of the secret, not the secret (secret_id, private_key_id)"},
	{Name: "_ids", Suffix: true, Why: "identifiers"},
	{Name: "_at", Suffix: true, Why: "a timestamp"},
	{Name: "_expires_at", Suffix: true, Why: "a timestamp (password_expires_at)"},
	{Name: "_updated_at", Suffix: true, Why: "a timestamp"},
	{Name: "_created_at", Suffix: true, Why: "a timestamp"},
	{Name: "_policy", Suffix: true, Why: "the rules for a password, not a password"},
	{Name: "_algorithm", Suffix: true, Why: "the key's algorithm (privateKeyAlgorithm)"},
	{Name: "_alg", Suffix: true, Why: "the key's algorithm"},
	{Name: "_type", Suffix: true, Why: "a kind of credential (access_token_type)"},
	{Name: "_kind", Suffix: true, Why: "a kind of credential"},
	{Name: "_name", Suffix: true, Why: "a name (secret_name)"},
	{Name: "_ref", Suffix: true, Why: "a reference to where the secret is stored"},
	{Name: "_version", Suffix: true, Why: "a version number"},
	{Name: "_length", Suffix: true, Why: "a length"},
	{Name: "_status", Suffix: true, Why: "a state"},
	{Name: "_enabled", Suffix: true, Why: "a flag"},
	{Name: "_required", Suffix: true, Why: "a flag"},
	{Name: "_set", Suffix: true, Why: "a flag (password_set)"},
	{Name: "next_page_token", Why: "a page cursor of the list APIs, not a credential"},
	{Name: "page_token", Why: "a page cursor of the list APIs, not a credential"},
	{Name: "secret", Tools: secretManagerTools, Container: true, Why: "secret_create's answer: the secret's metadata (id, path, description; secret_create drops the payload)"},
	{Name: "secrets", Tools: secretManagerTools, Container: true, Why: "secret_list's answer: the secrets' metadata (id, name, path, description; values only from secret_value, H5)"},
}

// PairNames are the fields that name the value of a name/value pair.
var PairNames = []string{"name", "key"}

// PairValue is the field that holds the value of a name/value pair.
const PairValue = "value"

// pairSecretWords are the last words that make the name of a name/value
// pair a credential beyond the roots of a key (GITHUB_TOKEN, DB_PASS,
// MYSQL_PWD, AWS_ACCESS_KEY).
var pairSecretWords = []string{"token", "tokens", "pass", "passes", "pwd", "pwds", "credential", "credentials", "key", "keys"}

// KeySep reports whether r separates the words of a key: "_", "-", "." and
// a space.
func KeySep(r rune) bool { return r == '_' || r == '-' || r == '.' || r == ' ' }

// NormKey lowercases a key and drops its separators (KeySep).
func NormKey(k string) string {
	return strings.Map(func(r rune) rune {
		if KeySep(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, k)
}

// KeyWords splits a key into lowercase words at a separator (KeySep), a
// capital letter after a lowercase one or a digit, and an acronym-to-TitleCase
// boundary (e.g. DBPass -> ["db", "pass"]).
func KeyWords(k string) []string {
	var words []string
	var cur []rune
	runes := []rune(k)
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	for i, r := range runes {
		var prev rune
		if i > 0 {
			prev = runes[i-1]
		}
		switch {
		case KeySep(r):
			flush()
		case unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)):
			flush()
			cur = append(cur, r)
		case unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return words
}

// HoldsObjects reports whether v is a JSON object or a non-empty list of
// JSON objects only.
func HoldsObjects(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		return true
	case []any:
		for _, x := range t {
			if _, ok := x.(map[string]any); !ok {
				return false
			}
		}
		return len(t) > 0
	}
	return false
}

// NonSecret reports whether NonSecretFields excepts key k (holding v) in
// the result of tool.
func NonSecret(tool, k string, v any) bool {
	return NonSecretBool(tool, k, HoldsObjects(v))
}

// NonSecretBool reports whether NonSecretFields excepts key k when holdsObjects
// says whether its value is an object or a non-empty list of objects.
func NonSecretBool(tool, k string, holdsObjects bool) bool {
	words := KeyWords(k)
	for _, f := range NonSecretFields {
		if f.Tools != nil && !slices.Contains(f.Tools, tool) {
			continue
		}
		if f.Container && !holdsObjects {
			continue
		}
		if !f.Suffix {
			if NormKey(k) == NormKey(f.Name) {
				return true
			}
			continue
		}
		suf := KeyWords(f.Name)
		if len(words) > len(suf) && slices.Equal(words[len(words)-len(suf):], suf) {
			return true
		}
	}
	return false
}

// HasRoot reports whether key k holds a root of Fields.
func HasRoot(k string) bool {
	n := NormKey(k)
	for _, f := range Fields {
		root := NormKey(f.Name)
		if f.Exact && n == root || !f.Exact && strings.Contains(n, root) {
			return true
		}
	}
	return false
}

var nonSecretTokenPrefixes = []string{
	"max", "min", "num", "total", "prompt", "completion", "input", "output", "context",
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasURLPassword(s string) bool {
	if !strings.Contains(s, "//") {
		return false
	}
	if len(URLPasswords(s)) > 0 {
		return true
	}
	if u, err := url.Parse(s); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			return true
		}
	}
	return false
}

// PairNameSecret reports whether a pair named name holds a credential based on
// its key name alone (ignoring URL passwords inside value).
func PairNameSecret(tool, name string, holdsObjects bool) bool {
	if NonSecretBool(tool, name, holdsObjects) {
		return false
	}
	if HasRoot(name) {
		return true
	}
	words := KeyWords(name)
	for len(words) > 1 && isAllDigits(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	last := strings.TrimRight(words[len(words)-1], "0123456789")
	if !slices.Contains(pairSecretWords, last) {
		return false
	}
	if len(words) >= 2 {
		prev := words[len(words)-2]
		if prev == "public" {
			return false
		}
		if last == "tokens" && slices.Contains(nonSecretTokenPrefixes, prev) {
			return false
		}
	}
	return true
}

// PairSecret reports whether a pair named name holds a credential in value:
// the name holds a root of a key (HasRoot) or ends in pairSecretWords, not
// excepted by NonSecretFields; or the value is a URL with a password in it.
func PairSecret(tool, name string, value any) bool {
	if s, ok := value.(string); ok && hasURLPassword(s) {
		return true
	}
	return PairNameSecret(tool, name, HoldsObjects(value))
}

func scanURLCandidates(s string, visit func(cand string) bool) {
	if visit(strings.TrimSpace(s)) {
		return
	}
	rest := s
	for {
		idx := strings.Index(rest, "://")
		if idx < 0 {
			break
		}
		start := idx
		for start > 0 && isSchemeChar(rest[start-1]) {
			start--
		}
		for start < idx && !('a' <= rest[start] && rest[start] <= 'z' || 'A' <= rest[start] && rest[start] <= 'Z') {
			start++
		}
		end := idx + 3
		inBracket := false
		for end < len(rest) {
			c := rest[end]
			if isURLStop(c) {
				break
			}
			if c == '[' && (end == idx+3 || rest[end-1] == '@') {
				inBracket = true
			} else if c == ']' && inBracket {
				inBracket = false
			}
			end++
		}
		if start < idx {
			candEnd := end
			for candEnd > idx+3 {
				last := rest[candEnd-1]
				if strings.IndexByte(".,;)>!:", last) >= 0 {
					candEnd--
					continue
				}
				if last == ']' {
					auth := rest[idx+3 : candEnd]
					if at := strings.LastIndexByte(auth, '@'); at >= 0 {
						auth = auth[at+1:]
					}
					if strings.HasPrefix(auth, "[") && strings.Count(auth, "[") == strings.Count(auth, "]") {
						break
					}
					candEnd--
					continue
				}
				break
			}
			if visit(rest[start:candEnd]) {
				return
			}
		}
		rest = rest[idx+3:]
	}
}

// HasURLUserinfo reports whether s contains a URL with userinfo (even when the
// password carries unencoded '/', '?' or '#' before '@host').
func HasURLUserinfo(s string) bool {
	if !strings.Contains(s, "://") {
		return false
	}
	found := false
	scanURLCandidates(s, func(cand string) bool {
		if _, _, hasUser := extractURLUserinfo(cand); hasUser {
			found = true
			return true
		}
		if u, err := url.Parse(cand); err == nil && u.User != nil {
			found = true
			return true
		}
		return false
	})
	if found {
		return true
	}
	return len(URLPasswords(s)) > 0
}

// URLPasswords extracts userinfo passwords from any scheme://[user]:pass@host
// URLs in s (decoded, canonical re-encoded, and raw substring between ':' and '@'
// in the URL authority, including unencoded '/', '?' or '#' before '@host').
func URLPasswords(s string) []string {
	if !strings.Contains(s, "://") {
		return nil
	}
	var out []string
	addURL := func(cand string) {
		rawPass, hasPass, hasUser := extractURLUserinfo(cand)
		if hasUser && hasPass && rawPass != "" {
			out = append(out, rawPass)
			if unesc, err := url.PathUnescape(rawPass); err == nil && unesc != "" && unesc != rawPass {
				out = append(out, unesc)
			}
			if strings.ContainsAny(rawPass, "/?#@") {
				return
			}
		}
		u, err := url.Parse(cand)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User == nil {
			return
		}
		if pass, has := u.User.Password(); has && pass != "" {
			out = append(out, pass)
		}
		if _, encPass, ok := strings.Cut(u.User.String(), ":"); ok && encPass != "" {
			out = append(out, encPass)
		}
		if !hasUser {
			if idx := strings.Index(cand, "://"); idx >= 0 {
				rest := cand[idx+3:]
				if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
					rest = rest[:cut]
				}
				if at := strings.LastIndexByte(rest, '@'); at > 0 {
					if _, rawP, ok := strings.Cut(rest[:at], ":"); ok && rawP != "" {
						out = append(out, rawP)
					}
				}
			}
		}
	}
	scanURLCandidates(s, func(cand string) bool {
		addURL(cand)
		return false
	})
	return out
}

func extractURLUserinfo(cand string) (rawPass string, hasPass bool, hasUser bool) {
	idx := strings.Index(cand, "://")
	if idx <= 0 {
		return "", false, false
	}
	first := cand[0]
	if !('a' <= first && first <= 'z' || 'A' <= first && first <= 'Z') {
		return "", false, false
	}
	for i := 0; i < idx; i++ {
		if !isSchemeChar(cand[i]) {
			return "", false, false
		}
	}
	rest := cand[idx+3:]
	if !strings.Contains(rest, "@") {
		return "", false, false
	}
	stdAuth := rest
	if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
		stdAuth = rest[:cut]
	}
	stdAt := strings.LastIndexByte(stdAuth, '@')
	if stdAt < 0 {
		// When the authority segment before the first '/', '?' or '#' contains
		// no '@', it can only be a userinfo prefix if it has ':'. If it is
		// already a concrete host:port (dotted domain, localhost or IPv6
		// literal with a valid port), any '@' further right belongs to the
		// path, query or fragment rather than userinfo. A bare single-label
		// prefix like "ops:1234" is not treated as host:port so passwords
		// starting with digits ("ops:1234/Cd@host") are still extracted.
		if !strings.Contains(stdAuth, ":") {
			return "", false, false
		}
		if _, concrete, _, ok := parseHostAfterAt(stdAuth); ok && concrete {
			return "", false, false
		}
	}
	type atCand struct {
		at       int
		pass     string
		hasColon bool
		rich     bool
	}
	var cands []atCand
	if stdAt >= 0 {
		if _, concrete, hasPort, stdOK := parseHostAfterAt(rest[stdAt+1:]); stdOK {
			_, pass, ok := strings.Cut(stdAuth[:stdAt], ":")
			cands = append(cands, atCand{at: stdAt, pass: pass, hasColon: ok, rich: concrete || hasPort})
		}
	}
	// Scan '@' positions after stdAt to support unencoded '/', '?', '#' or '@'
	// inside userinfo passwords before '@host'.
	for at := stdAt + 1; at < len(rest); at++ {
		if rest[at] != '@' || at == 0 {
			continue
		}
		_, concrete, hasPort, ok := parseHostAfterAt(rest[at+1:])
		if !ok {
			continue
		}
		userinfo := rest[:at]
		user, pass, hasColon := strings.Cut(userinfo, ":")
		if !hasColon || (user == "" && pass == "") || strings.ContainsAny(user, "/?#") {
			continue
		}
		cands = append(cands, atCand{at: at, pass: pass, hasColon: true, rich: concrete || hasPort})
	}
	if len(cands) == 0 {
		return "", false, false
	}
	// Prefer the rightmost rich '@host' candidate before any query/fragment
	// ('?' / '#') or scoped path ('/@') following an earlier rich host, so
	// double-'@' passwords (ops:ab/c@d.e/f@charts.example.com) are captured in
	// full without swallowing '@...' in ?maintainer=ops@example.com or /@team.io.
	bestIdx := -1
	for i, c := range cands {
		if !c.rich {
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		prev := cands[bestIdx]
		between := rest[prev.at+1 : c.at]
		if rest[c.at-1] == '/' || strings.ContainsAny(between, "?#") {
			break
		}
		bestIdx = i
	}
	if bestIdx >= 0 {
		return cands[bestIdx].pass, cands[bestIdx].hasColon, true
	}
	last := cands[len(cands)-1]
	return last.pass, last.hasColon, true
}

func parseHostAfterAt(afterAt string) (host string, concrete bool, hasPort bool, ok bool) {
	hostPort := afterAt
	if cut := strings.IndexAny(afterAt, "/?#"); cut >= 0 {
		hostPort = afterAt[:cut]
	}
	if hostPort == "" {
		return "", false, false, false
	}
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return "", false, false, false
		}
		ipLit := hostPort[1:closeIdx]
		if zoneIdx := strings.IndexByte(ipLit, '%'); zoneIdx >= 0 {
			ipLit = ipLit[:zoneIdx]
		}
		if net.ParseIP(ipLit) == nil {
			return "", false, false, false
		}
		rem := hostPort[closeIdx+1:]
		if rem != "" {
			if !strings.HasPrefix(rem, ":") || !isValidPort(rem[1:]) {
				return "", false, false, false
			}
			hasPort = true
		}
		return hostPort[:closeIdx+1], true, hasPort, true
	}
	host = hostPort
	if h, port, hasColon := strings.Cut(hostPort, ":"); hasColon {
		if !isValidPort(port) {
			return "", false, false, false
		}
		host = h
		hasPort = true
	}
	if host == "" || !isValidHostName(host) {
		return "", false, false, false
	}
	concrete = strings.Contains(host, ".") || strings.EqualFold(host, "localhost")
	return host, concrete, hasPort, true
}

func isValidHostName(host string) bool {
	hasAlnum := false
	for i := 0; i < len(host); {
		if host[i] == '%' {
			if i+2 >= len(host) || !isHexDigit(host[i+1]) || !isHexDigit(host[i+2]) {
				return false
			}
			hasAlnum = true
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(host[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			hasAlnum = true
		case unicode.IsMark(r) || r == '-' || r == '.' || r == '_' || r == '~':
		default:
			return false
		}
		i += size
	}
	return hasAlnum
}

func isHexDigit(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func isValidPort(p string) bool {
	if len(p) < 1 || len(p) > 5 || !isAllDigits(p) {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		n = n*10 + int(p[i]-'0')
	}
	return n >= 1 && n <= 65535
}

func isSchemeChar(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'
}

func isURLStop(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>', '{', '}':
		return true
	}
	return false
}
