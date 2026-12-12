// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	// redactedPlaceholder replaces masked secrets and reflected request inputs
	// in Cloud.ru API error responses.
	redactedPlaceholder = "[REDACTED]"

	// minRegisteredSecretLen guards against masking short common words when
	// callers register active credentials or tokens.
	minRegisteredSecretLen = 8

	// minEnvSecretLen is the minimum length for secret environment variables
	// automatically scanned during error body sanitization.
	minEnvSecretLen = 6

	// maxRegisteredSecrets bounds memory in long-running processes that rotate
	// short-lived tokens.
	maxRegisteredSecrets = 1024
)

var (
	processSecretsMu  sync.RWMutex
	processSecrets    []string
	processSecretsSet = map[string]struct{}{}
)

// secretEnvVarSet lists environment variables whose values are masked if they
// are reflected in an API error body.
var secretEnvVarSet = map[string]bool{
	"CLOUDRU_SECRET":                       true,
	"CLOUDRU_KEY_SECRET":                   true,
	"EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET": true,
	"CLOUDRU_S3_SECRET_KEY":                true,
	"CLOUDRU_ACCESS_TOKEN":                 true,
	"MCP_BEARER_TOKEN":                     true,
}

// RegisterProcessSecret adds secret to the process-wide list of active secrets
// masked by SanitizeCloudBody. Short values (< 8 bytes) and the redaction
// placeholder itself are ignored so ordinary error words are never masked.
func RegisterProcessSecret(secret string) {
	s := strings.TrimSpace(secret)
	if len(s) < minRegisteredSecretLen || s == redactedPlaceholder {
		return
	}
	processSecretsMu.Lock()
	defer processSecretsMu.Unlock()
	if _, exists := processSecretsSet[s]; exists {
		return
	}
	if len(processSecrets) >= maxRegisteredSecrets {
		evict := processSecrets[0]
		copy(processSecrets, processSecrets[1:])
		processSecrets = processSecrets[:len(processSecrets)-1]
		delete(processSecretsSet, evict)
	}
	processSecrets = append(processSecrets, s)
	processSecretsSet[s] = struct{}{}
}

const secretPairKeys = `CLOUDRU_SECRET|CLOUDRU_KEY_SECRET|CLOUDRU_API_KEY|CLOUDRU_ACCESS_TOKEN|CLOUDRU_S3_SECRET_KEY|EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET|MCP_BEARER_TOKEN|` +
	`client_secret|clientSecret|access_token|accessToken|refresh_token|refreshToken|id_token|idToken|bearer_token|bearerToken|` +
	`secret_key|secretKey|api_secret|apiSecret|api_key|apiKey|private_key|privateKey|x-api-key|x_api_key`

var (
	// JSON "authorization": "..." (plain and escaped).
	authJSONRe        = regexp.MustCompile(`(?i)("(?:proxy-)?authorization"\s*:\s*")([^"]*)(")`)
	authJSONEscapedRe = regexp.MustCompile(`(?i)(\\"(?:proxy-)?authorization\\"\s*:\s*\\")([^\\"]*)(\\")`)

	// HTTP header Authorization: ... (single-pass across SigV4, scheme+token, bare value).
	authHeaderRe = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization[ \t]*:[ \t]*)(?:(AWS4-HMAC-SHA256)[ \t]+(?:\[REDACTED\]|[^\r\n"'}\]]+)|(Bearer|Basic|Token|Digest)[ \t]+(\[REDACTED\]|[^\s"',;}\])<>\\]+)|(\[REDACTED\]|[^\s"',;}\])<>\\]+))`)

	// Standalone Bearer <token> outside an Authorization header.
	bearerTokenRe = regexp.MustCompile(`(?i)\bBearer[ \t]+(\[REDACTED\]|[^\s"',;}\])<>\\]+)`)

	// JWT-like tokens (3-segment eyJ... or truncated 2-segment eyJ....eyJ...).
	jwtLikeRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.(?:eyJ[A-Za-z0-9_-]{4,}(?:\.[A-Za-z0-9_-]*)?|[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]+)`)

	// Known secret key-value pairs in JSON and text.
	secretJSONRe        = regexp.MustCompile(`(?i)("(?:` + secretPairKeys + `)"\s*:\s*")([^"]*)(")`)
	secretJSONEscapedRe = regexp.MustCompile(`(?i)(\\"(?:` + secretPairKeys + `)\\"\s*:\s*\\")([^\\"]*)(\\")`)
	secretPairRe        = regexp.MustCompile(`(?i)\b(` + secretPairKeys + `)([ \t]*=[ \t]*|[ \t]*:[ \t]*)(?:"([^"]*)"|'([^']*)'|(\[REDACTED\]|[^\s"',;&}\])<>\\]+))`)

	// Fallback scanner for truncated JSON validation payloads with detail[].input.
	detailArrayStartRe = regexp.MustCompile(`(?i)"detail"\s*:\s*\[`)
	inputKeyRe         = regexp.MustCompile(`(?i)("input"\s*:\s*)`)
)

// bearerProseWords are ordinary English words that follow "Bearer " in error
// prose ("invalid Bearer token", "Bearer authentication required") and are not
// reflected token values.
var bearerProseWords = map[string]bool{
	"token":          true,
	"tokens":         true,
	"auth":           true,
	"authentication": true,
	"authorization":  true,
	"header":         true,
	"scheme":         true,
	"credentials":    true,
	"required":       true,
	"missing":        true,
	"invalid":        true,
	"expired":        true,
	"is":             true,
	"not":            true,
}

// SanitizeCloudBody removes reflected credentials, tokens and validation input
// payloads from a Cloud.ru HTTP error response body while preserving error
// structure, status context, and ordinary non-secret messages.
func SanitizeCloudBody(body string) string {
	if body == "" {
		return body
	}
	s := redactDetailInput(body)
	s = maskAuthAndTokens(s)
	s = maskSecretPairs(s)
	s = maskProcessSecrets(s)
	return s
}

// redactDetailInput replaces detail[].input values in FastAPI/Pydantic-style
// validation error JSON with "[REDACTED]", keeping loc, type and msg intact.
// Non-matching JSON and plain text are returned untouched to preserve original
// formatting.
func redactDetailInput(body string) string {
	low := strings.ToLower(body)
	if !strings.Contains(low, "detail") || !strings.Contains(low, "input") {
		return body
	}

	// Fast path: whole body is valid JSON.
	trimmed := strings.TrimSpace(body)
	if val, ok := decodeSingleJSON(trimmed); ok {
		if redactDetailInputValue(val) {
			if out, err := marshalCompactJSON(val); err == nil {
				return out
			}
		}
		return body
	}

	// Embedded JSON object(s) inside text (e.g. prefixed gateway error).
	if replaced, ok := redactEmbeddedDetailJSON(body); ok {
		return replaced
	}

	// Truncated JSON fallback: if the body contains `"detail": [` and `"input":`,
	// replace every `"input"` value after `"detail": [` up to its end or EOF.
	if loc := detailArrayStartRe.FindStringIndex(body); loc != nil {
		return redactTruncatedDetailInputs(body, loc[1])
	}
	return body
}

func decodeSingleJSON(s string) (any, bool) {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	// Ensure no trailing non-whitespace tokens remain.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return v, true
}

func redactDetailInputValue(v any) bool {
	changed := false
	switch node := v.(type) {
	case map[string]any:
		for k, val := range node {
			if strings.EqualFold(k, "detail") {
				if items, ok := val.([]any); ok {
					for _, elem := range items {
						if item, ok := elem.(map[string]any); ok {
							for ik, iv := range item {
								if strings.EqualFold(ik, "input") {
									if s, ok := iv.(string); !ok || s != redactedPlaceholder {
										item[ik] = redactedPlaceholder
										changed = true
									}
								}
							}
						}
					}
				}
			}
			if redactDetailInputValue(val) {
				changed = true
			}
		}
	case []any:
		for _, elem := range node {
			if redactDetailInputValue(elem) {
				changed = true
			}
		}
	}
	return changed
}

func redactEmbeddedDetailJSON(body string) (string, bool) {
	var b strings.Builder
	last := 0
	modified := false
	for i := 0; i < len(body); i++ {
		if body[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(body[i:]))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			continue
		}
		end := i + int(dec.InputOffset())
		if end <= i || end > len(body) {
			continue
		}
		if redactDetailInputValue(v) {
			if out, err := marshalCompactJSON(v); err == nil {
				b.WriteString(body[last:i])
				b.WriteString(out)
				last = end
				modified = true
				i = end - 1
			}
		}
	}
	if !modified {
		return body, false
	}
	b.WriteString(body[last:])
	return b.String(), true
}

func redactTruncatedDetailInputs(body string, from int) string {
	tail := body[from:]
	locs := inputKeyRe.FindAllStringSubmatchIndex(tail, -1)
	if len(locs) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString(body[:from])
	last := 0
	for _, loc := range locs {
		if loc[0] < last {
			continue
		}
		valStart := loc[1]
		valEnd := jsonValueEnd(tail, valStart)
		b.WriteString(tail[last:valStart])
		b.WriteString(`"` + redactedPlaceholder + `"`)
		last = valEnd
	}
	b.WriteString(tail[last:])
	return b.String()
}

// jsonValueEnd returns the byte index right after the JSON value starting at i,
// or len(s) if the value is truncated before its closing delimiter.
func jsonValueEnd(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	switch s[i] {
	case '"':
		for j := i + 1; j < len(s); j++ {
			if s[j] == '\\' {
				j++
				continue
			}
			if s[j] == '"' {
				return j + 1
			}
		}
		return len(s)
	case '{', '[':
		depth := 0
		inStr := false
		for j := i; j < len(s); j++ {
			if inStr {
				if s[j] == '\\' {
					j++
					continue
				}
				if s[j] == '"' {
					inStr = false
				}
				continue
			}
			switch s[j] {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return len(s)
	default:
		for j := i; j < len(s); j++ {
			switch s[j] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return j
			}
		}
		return len(s)
	}
}

func marshalCompactJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func maskAuthAndTokens(s string) string {
	redactAuthJSON := func(re *regexp.Regexp, in string) string {
		return re.ReplaceAllStringFunc(in, func(match string) string {
			sub := re.FindStringSubmatch(match)
			if len(sub) != 4 {
				return match
			}
			val := strings.TrimSpace(sub[2])
			if val == "" || val == redactedPlaceholder || strings.EqualFold(val, "Bearer "+redactedPlaceholder) {
				return match
			}
			if len(val) > len("bearer ") && strings.EqualFold(val[:7], "bearer ") {
				return sub[1] + "Bearer " + redactedPlaceholder + sub[3]
			}
			return sub[1] + redactedPlaceholder + sub[3]
		})
	}
	s = redactAuthJSON(authJSONRe, s)
	s = redactAuthJSON(authJSONEscapedRe, s)

	s = authHeaderRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := authHeaderRe.FindStringSubmatch(match)
		if len(sub) != 6 {
			return match
		}
		prefix := sub[1]
		switch {
		case sub[2] != "": // AWS4-HMAC-SHA256 ...
			return prefix + sub[2] + " " + redactedPlaceholder
		case sub[3] != "": // Bearer / Basic / Token / Digest <val>
			scheme := sub[3]
			if strings.EqualFold(scheme, "bearer") {
				scheme = "Bearer"
			}
			return prefix + scheme + " " + redactedPlaceholder
		default: // bare Authorization: <val>
			return prefix + redactedPlaceholder
		}
	})

	s = bearerTokenRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := bearerTokenRe.FindStringSubmatch(match)
		if len(sub) != 2 {
			return match
		}
		tok := sub[1]
		if tok == redactedPlaceholder {
			return "Bearer " + redactedPlaceholder
		}
		if bearerProseWords[strings.TrimRight(strings.ToLower(tok), ":.,;!?")] {
			return match
		}
		return "Bearer " + redactedPlaceholder
	})

	s = jwtLikeRe.ReplaceAllString(s, redactedPlaceholder)
	return s
}

func maskSecretPairs(s string) string {
	redactJSON := func(re *regexp.Regexp, in string) string {
		return re.ReplaceAllStringFunc(in, func(match string) string {
			sub := re.FindStringSubmatch(match)
			if len(sub) != 4 {
				return match
			}
			if sub[2] == "" || sub[2] == redactedPlaceholder {
				return match
			}
			return sub[1] + redactedPlaceholder + sub[3]
		})
	}
	s = redactJSON(secretJSONRe, s)
	s = redactJSON(secretJSONEscapedRe, s)

	s = secretPairRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := secretPairRe.FindStringSubmatch(match)
		if len(sub) != 6 {
			return match
		}
		key, sep := sub[1], sub[2]
		switch {
		case sub[3] != "":
			if sub[3] == redactedPlaceholder {
				return match
			}
			return key + sep + `"` + redactedPlaceholder + `"`
		case sub[4] != "":
			if sub[4] == redactedPlaceholder {
				return match
			}
			return key + sep + `'` + redactedPlaceholder + `'`
		case sub[5] != "":
			if sub[5] == redactedPlaceholder {
				return match
			}
			return key + sep + redactedPlaceholder
		default:
			return match
		}
	})
	return s
}

func maskProcessSecrets(s string) string {
	needles := collectSecretNeedles()
	if len(needles) == 0 {
		return s
	}
	pairs := make([]string, 0, len(needles)*2)
	for _, n := range needles {
		pairs = append(pairs, n, redactedPlaceholder)
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

func collectSecretNeedles() []string {
	seen := map[string]struct{}{}
	add := func(secret string, minLen int) {
		secret = strings.TrimSpace(secret)
		if len(secret) < minLen || secret == redactedPlaceholder {
			return
		}
		variants := []string{secret}
		if je := jsonEscapeInner(secret, false); je != "" && je != secret {
			variants = append(variants, je)
			if je2 := jsonEscapeInner(je, false); je2 != "" && je2 != je {
				variants = append(variants, je2)
			}
		}
		if jeHTML := jsonEscapeInner(secret, true); jeHTML != "" && jeHTML != secret {
			variants = append(variants, jeHTML)
		}
		if qe := url.QueryEscape(secret); qe != secret {
			variants = append(variants, qe)
		}
		if pe := url.PathEscape(secret); pe != secret {
			variants = append(variants, pe)
		}
		for _, v := range variants {
			if len(v) >= minLen && v != redactedPlaceholder {
				seen[v] = struct{}{}
			}
		}
	}

	processSecretsMu.RLock()
	for _, sec := range processSecrets {
		add(sec, minRegisteredSecretLen)
	}
	processSecretsMu.RUnlock()

	for _, entry := range os.Environ() {
		name, val, ok := strings.Cut(entry, "=")
		if !ok || val == "" {
			continue
		}
		if secretEnvVarSet[name] {
			add(val, minEnvSecretLen)
			continue
		}
		if name == "CLOUDRU_API_KEY" {
			apiKey := strings.TrimSpace(val)
			add(apiKey, minEnvSecretLen)
			if _, sec, ok := strings.Cut(apiKey, ":"); ok {
				add(sec, minEnvSecretLen)
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func jsonEscapeInner(s string, escapeHTML bool) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(s); err != nil {
		return ""
	}
	out := strings.TrimSuffix(buf.String(), "\n")
	if len(out) >= 2 && out[0] == '"' && out[len(out)-1] == '"' {
		return out[1 : len(out)-1]
	}
	return ""
}
