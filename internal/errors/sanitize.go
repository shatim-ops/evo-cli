// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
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

// secretJSONKeySet lists lowercased JSON object keys whose string values are
// always masked when sanitizing parsed JSON error payloads.
var secretJSONKeySet = map[string]bool{
	"cloudru_secret":                       true,
	"cloudru_key_secret":                   true,
	"cloudru_api_key":                      true,
	"cloudru_access_token":                 true,
	"cloudru_s3_secret_key":                true,
	"evolution_service_account_key_secret": true,
	"mcp_bearer_token":                     true,
	"client_secret":                        true,
	"clientsecret":                         true,
	"access_token":                         true,
	"accesstoken":                          true,
	"refresh_token":                        true,
	"refreshtoken":                         true,
	"id_token":                             true,
	"idtoken":                              true,
	"bearer_token":                         true,
	"bearertoken":                          true,
	"secret_key":                           true,
	"secretkey":                            true,
	"api_secret":                           true,
	"apisecret":                            true,
	"api_key":                              true,
	"apikey":                               true,
	"private_key":                          true,
	"privatekey":                           true,
	"x-api-key":                            true,
	"x_api_key":                            true,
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
	authJSONRe        = regexp.MustCompile(`(?i)("(?:proxy-)?authorization"\s*:\s*")((?:\\.|[^"\\])*)(")`)
	authJSONEscapedRe = regexp.MustCompile(`(?i)(\\"(?:proxy-)?authorization\\"\s*:\s*\\")([^\\"]*)(\\")`)

	// HTTP header Authorization: ... (single-pass across SigV4, scheme+token, bare value).
	// Raw variant handles JSON-escaped sequences (e.g. \" and \/) without stopping early,
	// while stopping at an unescaped JSON closing quote.
	authHeaderRawRe     = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization[ \t]*:[ \t]*)(?:(AWS4-HMAC-SHA256)[ \t]+(?:\[REDACTED\]|(?:\\.|[^\r\n"'}\]])+)|(Bearer|Basic|Token|Digest)[ \t]+(\[REDACTED\]|(?:\\.|[^\s"',;}\])<>\\])+)|(\[REDACTED\]|(?:\\.|[^\s"',;}\])<>\\])+))`)
	authHeaderDecodedRe = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization[ \t]*:[ \t]*)(?:(AWS4-HMAC-SHA256)[ \t]+(?:\[REDACTED\]|[^\r\n"'}\]]+)|(Bearer|Basic|Token|Digest)[ \t]+(\[REDACTED\]|[^\s',;}\])<>]+)|(\[REDACTED\]|[^\s',;}\])<>]+))`)

	// Standalone Bearer <token> outside an Authorization header.
	bearerTokenRawRe     = regexp.MustCompile(`(?i)\bBearer[ \t]+(\[REDACTED\]|(?:\\.|[^\s"',;}\])<>\\])+)`)
	bearerTokenDecodedRe = regexp.MustCompile(`(?i)\bBearer[ \t]+(\[REDACTED\]|[^\s',;}\])<>]+)`)

	// JWT-like tokens (3-segment eyJ... or truncated 2-segment eyJ....eyJ...).
	jwtLikeRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_+/=-]{4,}\.(?:eyJ[A-Za-z0-9_+/=-]{4,}(?:\.[A-Za-z0-9_+/=-]*)?|[A-Za-z0-9_+/=-]{4,}\.[A-Za-z0-9_+/=-]+)`)

	// Known secret key-value pairs in JSON and text.
	secretJSONRe        = regexp.MustCompile(`(?i)("(?:` + secretPairKeys + `)"\s*:\s*")((?:\\.|[^"\\])*)(")`)
	secretJSONEscapedRe = regexp.MustCompile(`(?i)(\\"(?:` + secretPairKeys + `)\\"\s*:\s*\\")([^\\"]*)(\\")`)
	secretPairRawRe     = regexp.MustCompile(`(?i)\b(` + secretPairKeys + `)([ \t]*=[ \t]*|[ \t]*:[ \t]*)(?:"((?:\\.|[^"\\])*)"|'([^']*)'|(\[REDACTED\]|(?:\\.|[^\s"',;&}\])<>\\])+))`)
	secretPairDecodedRe = regexp.MustCompile(`(?i)\b(` + secretPairKeys + `)([ \t]*=[ \t]*|[ \t]*:[ \t]*)(?:"([^"]*)"|'([^']*)'|(\[REDACTED\]|[^\s',;&}\])<>]+))`)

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
	baseSecrets := collectBaseSecrets()

	// Structured JSON path: decode once so JSON escapes (\", \/, \\, \uXXXX)
	// are normalized, sanitize every decoded string value and detail[].input,
	// and re-encode only when something was actually redacted.
	trimmed := strings.TrimSpace(body)
	if val, ok := decodeSingleJSON(trimmed); ok {
		ephemeral := collectJSONBodySecrets(val)
		secrets := mergeSecrets(baseSecrets, ephemeral)
		if sanitizeJSONNode(val, secrets) {
			if out, err := marshalCompactJSON(val); err == nil {
				return out
			}
		}
		return body
	}

	// Non-JSON / embedded JSON / truncated JSON / XML / plain text path.
	s := redactDetailInput(body)
	ephemeral := extractTextSecrets(s, false)
	secrets := mergeSecrets(baseSecrets, ephemeral)
	return sanitizeText(s, secrets, false)
}

func collectJSONBodySecrets(v any) []string {
	seen := map[string]struct{}{}
	add := func(cand string) {
		addExtractedSecret(seen, cand)
	}
	var walk func(node any)
	walk = func(node any) {
		switch x := node.(type) {
		case map[string]any:
			for k, val := range x {
				low := strings.ToLower(k)
				if str, ok := val.(string); ok {
					if low == "authorization" || low == "proxy-authorization" {
						trim := strings.TrimSpace(str)
						if len(trim) > len("bearer ") && strings.EqualFold(trim[:7], "bearer ") {
							add(strings.TrimSpace(trim[7:]))
						} else {
							add(trim)
						}
					} else if secretJSONKeySet[low] {
						add(str)
					}
					extractTextSecretsInto(str, true, add)
				} else {
					walk(val)
				}
			}
		case []any:
			for _, elem := range x {
				walk(elem)
			}
		case string:
			extractTextSecretsInto(x, true, add)
		}
	}
	walk(v)
	return sortedSecrets(seen)
}

func sanitizeJSONNode(v any, secrets []string) bool {
	changed := false
	switch node := v.(type) {
	case map[string]any:
		// First redact detail[].input in place.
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
		}
		// Sanitize every value and map key.
		type rename struct {
			oldKey, newKey string
			val            any
		}
		var renames []rename
		for k, val := range node {
			low := strings.ToLower(k)
			newVal := val
			valChanged := false
			switch x := val.(type) {
			case string:
				clean := sanitizeJSONFieldString(low, x, secrets)
				if clean != x {
					newVal = clean
					valChanged = true
					changed = true
				}
			default:
				if sanitizeJSONNode(val, secrets) {
					changed = true
				}
			}
			cleanKey := sanitizeText(k, secrets, true)
			if cleanKey != k {
				renames = append(renames, rename{oldKey: k, newKey: cleanKey, val: newVal})
				changed = true
			} else if valChanged {
				node[k] = newVal
			}
		}
		for _, r := range renames {
			delete(node, r.oldKey)
			node[r.newKey] = r.val
		}
	case []any:
		for i, elem := range node {
			switch x := elem.(type) {
			case string:
				clean := sanitizeText(x, secrets, true)
				if clean != x {
					node[i] = clean
					changed = true
				}
			default:
				if sanitizeJSONNode(elem, secrets) {
					changed = true
				}
			}
		}
	}
	return changed
}

func sanitizeJSONFieldString(lowKey, val string, secrets []string) string {
	if lowKey == "authorization" || lowKey == "proxy-authorization" {
		trim := strings.TrimSpace(val)
		if trim == "" || trim == redactedPlaceholder || strings.EqualFold(trim, "Bearer "+redactedPlaceholder) {
			return val
		}
		if len(trim) > len("bearer ") && strings.EqualFold(trim[:7], "bearer ") {
			return "Bearer " + redactedPlaceholder
		}
		return redactedPlaceholder
	}
	if secretJSONKeySet[lowKey] {
		if val == "" || val == redactedPlaceholder {
			return val
		}
		return redactedPlaceholder
	}
	return sanitizeText(val, secrets, true)
}

func sanitizeText(s string, secrets []string, decodedJSON bool) string {
	if s == "" {
		return s
	}
	// First replace exact/encoded occurrences of known + extracted secrets and
	// JWTs across all decoded views before pattern-based masking, so secrets
	// containing special characters (e.g. quotes or slashes) are redacted in full.
	s = maskSecretSpans(s, secrets)
	s = maskAuthAndTokens(s, decodedJSON)
	s = maskSecretPairs(s, decodedJSON)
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
	buf := make([]byte, 0, len(body))
	buf = append(buf, body[:from]...)
	last := 0
	for _, loc := range locs {
		if loc[0] < last {
			continue
		}
		valStart := loc[1]
		valEnd := jsonValueEnd(tail, valStart)
		buf = append(buf, tail[last:valStart]...)
		buf = append(buf, '"')
		buf = append(buf, redactedPlaceholder...)
		buf = append(buf, '"')
		last = valEnd
	}
	buf = append(buf, tail[last:]...)
	return string(buf)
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

func maskAuthAndTokens(s string, decodedJSON bool) string {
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

	authRe := authHeaderRawRe
	bearerRe := bearerTokenRawRe
	if decodedJSON {
		authRe = authHeaderDecodedRe
		bearerRe = bearerTokenDecodedRe
	}

	s = replaceSubmatchIndexes(s, authRe, func(in string, loc []int) string {
		prefix := in[loc[2]:loc[3]]
		switch {
		case loc[4] >= 0: // AWS4-HMAC-SHA256 ...
			return prefix + in[loc[4]:loc[5]] + " " + redactedPlaceholder
		case loc[6] >= 0: // Bearer / Basic / Token / Digest <val>
			scheme := in[loc[6]:loc[7]]
			if strings.EqualFold(scheme, "bearer") {
				scheme = "Bearer"
			}
			tok := in[loc[8]:loc[9]]
			suffix := ""
			if decodedJSON && loc[0] > 0 && in[loc[0]-1] == '"' && strings.HasSuffix(tok, `"`) {
				suffix = `"`
			}
			return prefix + scheme + " " + redactedPlaceholder + suffix
		default: // bare Authorization: <val>
			tok := in[loc[10]:loc[11]]
			suffix := ""
			if decodedJSON && loc[0] > 0 && in[loc[0]-1] == '"' && strings.HasSuffix(tok, `"`) {
				suffix = `"`
			}
			return prefix + redactedPlaceholder + suffix
		}
	})

	s = replaceSubmatchIndexes(s, bearerRe, func(in string, loc []int) string {
		tok := in[loc[2]:loc[3]]
		if tok == redactedPlaceholder {
			return "Bearer " + redactedPlaceholder
		}
		suffix := ""
		if decodedJSON && loc[0] > 0 && in[loc[0]-1] == '"' && strings.HasSuffix(tok, `"`) {
			tok = strings.TrimSuffix(tok, `"`)
			suffix = `"`
		}
		if bearerProseWords[strings.TrimRight(strings.ToLower(tok), ":.,;!?")] {
			return in[loc[0]:loc[1]]
		}
		return "Bearer " + redactedPlaceholder + suffix
	})

	s = jwtLikeRe.ReplaceAllString(s, redactedPlaceholder)
	return s
}

func maskSecretPairs(s string, decodedJSON bool) string {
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

	pairRe := secretPairRawRe
	if decodedJSON {
		pairRe = secretPairDecodedRe
	}

	s = replaceSubmatchIndexes(s, pairRe, func(in string, loc []int) string {
		key := in[loc[2]:loc[3]]
		sep := in[loc[4]:loc[5]]
		switch {
		case loc[6] >= 0:
			val := in[loc[6]:loc[7]]
			if val == "" || val == redactedPlaceholder {
				return in[loc[0]:loc[1]]
			}
			return key + sep + `"` + redactedPlaceholder + `"`
		case loc[8] >= 0:
			val := in[loc[8]:loc[9]]
			if val == "" || val == redactedPlaceholder {
				return in[loc[0]:loc[1]]
			}
			return key + sep + `'` + redactedPlaceholder + `'`
		case loc[10] >= 0:
			val := in[loc[10]:loc[11]]
			if val == "" || val == redactedPlaceholder {
				return in[loc[0]:loc[1]]
			}
			suffix := ""
			if decodedJSON && loc[0] > 0 && in[loc[0]-1] == '"' && strings.HasSuffix(val, `"`) {
				suffix = `"`
			}
			return key + sep + redactedPlaceholder + suffix
		default:
			return in[loc[0]:loc[1]]
		}
	})
	return s
}

func replaceSubmatchIndexes(s string, re *regexp.Regexp, fn func(in string, loc []int) string) string {
	locs := re.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	buf := make([]byte, 0, len(s))
	last := 0
	for _, loc := range locs {
		if loc[0] < last {
			continue
		}
		buf = append(buf, s[last:loc[0]]...)
		buf = append(buf, fn(s, loc)...)
		last = loc[1]
	}
	buf = append(buf, s[last:]...)
	return string(buf)
}

// extractTextSecrets finds reflected secret tokens inside a single response
// body (such as Bearer tokens or secret pairs that appear in an S3 response
// even when the command never called IAM) so bare and encoded copies of the
// same token elsewhere in that response are also redacted.
func extractTextSecrets(s string, decodedJSON bool) []string {
	seen := map[string]struct{}{}
	extractTextSecretsInto(s, decodedJSON, func(cand string) {
		addExtractedSecret(seen, cand)
	})
	return sortedSecrets(seen)
}

func extractTextSecretsInto(s string, decodedJSON bool, add func(string)) {
	if s == "" {
		return
	}
	authRe := authHeaderRawRe
	bearerRe := bearerTokenRawRe
	pairRe := secretPairRawRe
	if decodedJSON {
		authRe = authHeaderDecodedRe
		bearerRe = bearerTokenDecodedRe
		pairRe = secretPairDecodedRe
	}

	scan := func(text string, aRe, bRe, pRe *regexp.Regexp) {
		for _, m := range authJSONRe.FindAllStringSubmatch(text, -1) {
			if len(m) == 4 {
				val := strings.TrimSpace(m[2])
				if len(val) > len("bearer ") && strings.EqualFold(val[:7], "bearer ") {
					add(strings.TrimSpace(val[7:]))
				} else {
					add(val)
				}
			}
		}
		for _, m := range aRe.FindAllStringSubmatch(text, -1) {
			if len(m) == 6 {
				if m[4] != "" {
					add(m[4])
				} else if m[5] != "" {
					add(m[5])
				}
			}
		}
		for _, m := range bRe.FindAllStringSubmatch(text, -1) {
			if len(m) == 2 {
				tok := m[1]
				if !bearerProseWords[strings.TrimRight(strings.ToLower(tok), ":.,;!?")] {
					add(tok)
				}
			}
		}
		for _, m := range jwtLikeRe.FindAllString(text, -1) {
			add(m)
		}
		for _, m := range secretJSONRe.FindAllStringSubmatch(text, -1) {
			if len(m) == 4 {
				add(m[2])
			}
		}
		for _, m := range pRe.FindAllStringSubmatch(text, -1) {
			if len(m) == 6 {
				for _, idx := range []int{3, 4, 5} {
					if m[idx] != "" {
						add(m[idx])
					}
				}
			}
		}
	}

	scan(s, authRe, bearerRe, pairRe)

	// Also scan HTML/XML-decoded and JSON-unescaped views so secrets extracted
	// from raw XML (&quot;) or raw JSON (\/, \", \uXXXX) are normalized to raw form.
	if strings.IndexByte(s, '&') >= 0 {
		if unesc := html.UnescapeString(s); unesc != s {
			scan(unesc, authHeaderDecodedRe, bearerTokenDecodedRe, secretPairDecodedRe)
		}
	}
	if strings.IndexByte(s, '\\') >= 0 {
		if v := decodeJSONEscapeView(s); v.decoded != s {
			scan(v.decoded, authHeaderDecodedRe, bearerTokenDecodedRe, secretPairDecodedRe)
		}
	}
}

func addExtractedSecret(seen map[string]struct{}, cand string) {
	c := strings.TrimSpace(cand)
	if len(c) < minRegisteredSecretLen || c == redactedPlaceholder {
		return
	}
	if strings.Contains(c, redactedPlaceholder) {
		return
	}
	if bearerProseWords[strings.TrimRight(strings.ToLower(c), ":.,;!?")] {
		return
	}
	seen[c] = struct{}{}
	// Normalize common escaped forms back to canonical secret form so matching
	// views can locate every other representation of the same secret.
	if strings.IndexByte(c, '\\') >= 0 {
		if u := decodeJSONEscapeView(c).decoded; len(u) >= minRegisteredSecretLen && u != redactedPlaceholder {
			seen[u] = struct{}{}
			if strings.IndexByte(u, '\\') >= 0 {
				if u2 := decodeJSONEscapeView(u).decoded; len(u2) >= minRegisteredSecretLen && u2 != redactedPlaceholder {
					seen[u2] = struct{}{}
				}
			}
		}
	}
	if strings.IndexByte(c, '&') >= 0 {
		if u := html.UnescapeString(c); len(u) >= minRegisteredSecretLen && u != redactedPlaceholder {
			seen[u] = struct{}{}
		}
	}
	if strings.IndexByte(c, '%') >= 0 {
		if u := decodeURLView(c, false).decoded; len(u) >= minRegisteredSecretLen && u != redactedPlaceholder {
			seen[u] = struct{}{}
		}
	}
}

func collectBaseSecrets() []string {
	seen := map[string]struct{}{}
	add := func(secret string, minLen int) {
		secret = strings.TrimSpace(secret)
		if len(secret) < minLen || secret == redactedPlaceholder {
			return
		}
		seen[secret] = struct{}{}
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

	return sortedSecrets(seen)
}

func mergeSecrets(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return b
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		seen[s] = struct{}{}
	}
	for _, s := range b {
		seen[s] = struct{}{}
	}
	return sortedSecrets(seen)
}

func sortedSecrets(seen map[string]struct{}) []string {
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

// textView holds a decoded version of an input string together with a
// byte-accurate mapping from each decoded byte back to its span [start, end)
// in the original string. When start is nil, the view is the identity view.
type textView struct {
	decoded string
	start   []int
	end     []int
}

func (v textView) origRange(a, b int) (int, int) {
	if a >= b || a < 0 || b > len(v.decoded) {
		return 0, 0
	}
	if v.start == nil {
		return a, b
	}
	return v.start[a], v.end[b-1]
}

func (v textView) span(i int) (int, int) {
	if v.start == nil {
		return i, i + 1
	}
	return v.start[i], v.end[i]
}

type byteSpan struct {
	start int
	end   int
}

func maskSecretSpans(s string, secrets []string) string {
	views := buildTextViews(s)
	var spans []byteSpan

	for _, v := range views {
		for _, sec := range secrets {
			if len(sec) == 0 || len(sec) > len(v.decoded) {
				continue
			}
			off := 0
			for off <= len(v.decoded)-len(sec) {
				idx := strings.Index(v.decoded[off:], sec)
				if idx < 0 {
					break
				}
				a := off + idx
				b := a + len(sec)
				os, oe := v.origRange(a, b)
				if oe > os {
					spans = append(spans, byteSpan{start: os, end: oe})
				}
				off = b
			}
		}
		// Detect JWT-like tokens in every decoded view as well (e.g. %2E or \u0065
		// encoded JWTs reflected by services that never called IAM).
		for _, loc := range jwtLikeRe.FindAllStringIndex(v.decoded, -1) {
			os, oe := v.origRange(loc[0], loc[1])
			if oe > os {
				spans = append(spans, byteSpan{start: os, end: oe})
			}
		}
	}

	if len(spans) == 0 {
		return s
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	merged := make([]byteSpan, 0, len(spans))
	for _, sp := range spans {
		if len(merged) == 0 {
			merged = append(merged, sp)
			continue
		}
		last := &merged[len(merged)-1]
		if sp.start < last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
		} else {
			merged = append(merged, sp)
		}
	}

	buf := make([]byte, 0, len(s))
	pos := 0
	for _, sp := range merged {
		if sp.start > pos {
			buf = append(buf, s[pos:sp.start]...)
		}
		buf = append(buf, redactedPlaceholder...)
		pos = sp.end
	}
	if pos < len(s) {
		buf = append(buf, s[pos:]...)
	}
	return string(buf)
}

func buildTextViews(s string) []textView {
	views := make([]textView, 0, 8)
	seen := map[string]struct{}{s: {}}
	addView := func(v textView) bool {
		if _, dup := seen[v.decoded]; dup {
			return false
		}
		seen[v.decoded] = struct{}{}
		views = append(views, v)
		return true
	}

	raw := textView{decoded: s}
	views = append(views, raw)

	// URL percent-encoding views (%XX, %XX with '+' as space, and double %25XX).
	if strings.IndexByte(s, '%') >= 0 {
		u1 := decodeURLView(s, false)
		if addView(u1) && strings.IndexByte(u1.decoded, '%') >= 0 {
			addView(composeView(u1, func(in string) textView { return decodeURLView(in, false) }))
		}
		if strings.IndexByte(s, '+') >= 0 {
			u1p := decodeURLView(s, true)
			if addView(u1p) && strings.IndexByte(u1p.decoded, '%') >= 0 {
				addView(composeView(u1p, func(in string) textView { return decodeURLView(in, true) }))
			}
		}
	} else if strings.IndexByte(s, '+') >= 0 {
		addView(decodeURLView(s, true))
	}

	// JSON string escape views (single and double: \/, \", \\, \uXXXX).
	if strings.IndexByte(s, '\\') >= 0 {
		j1 := decodeJSONEscapeView(s)
		if addView(j1) {
			if strings.IndexByte(j1.decoded, '\\') >= 0 {
				addView(composeView(j1, decodeJSONEscapeView))
			}
			if strings.IndexByte(j1.decoded, '%') >= 0 {
				addView(composeView(j1, func(in string) textView { return decodeURLView(in, false) }))
			}
			if strings.IndexByte(j1.decoded, '&') >= 0 {
				addView(composeView(j1, decodeHTMLView))
			}
		}
	}

	// XML/HTML entity views (single, double, and combined with JSON/URL escapes).
	if strings.IndexByte(s, '&') >= 0 {
		h1 := decodeHTMLView(s)
		if addView(h1) {
			if strings.IndexByte(h1.decoded, '&') >= 0 {
				addView(composeView(h1, decodeHTMLView))
			}
			if strings.IndexByte(h1.decoded, '\\') >= 0 {
				hj := composeView(h1, decodeJSONEscapeView)
				if addView(hj) && strings.IndexByte(hj.decoded, '\\') >= 0 {
					addView(composeView(hj, decodeJSONEscapeView))
				}
			}
			if strings.IndexByte(h1.decoded, '%') >= 0 {
				addView(composeView(h1, func(in string) textView { return decodeURLView(in, false) }))
			}
		}
	}

	return views
}

func composeView(parent textView, decode func(string) textView) textView {
	child := decode(parent.decoded)
	if child.start == nil {
		return parent
	}
	if parent.start == nil {
		return child
	}
	n := len(child.decoded)
	start := make([]int, n)
	end := make([]int, n)
	for i := 0; i < n; i++ {
		cs, ce := child.span(i)
		if ce <= cs {
			ce = cs + 1
		}
		if cs < 0 {
			cs = 0
		}
		if ce > len(parent.decoded) {
			ce = len(parent.decoded)
		}
		ps, _ := parent.span(cs)
		_, pe := parent.span(ce - 1)
		start[i] = ps
		end[i] = pe
	}
	return textView{decoded: child.decoded, start: start, end: end}
}

func decodeURLView(s string, plusAsSpace bool) textView {
	var buf []byte
	var start []int
	var end []int
	changed := false
	for i := 0; i < len(s); {
		if s[i] == '%' && i+2 < len(s) {
			if hi, ok1 := fromHex(s[i+1]); ok1 {
				if lo, ok2 := fromHex(s[i+2]); ok2 {
					if !changed {
						buf, start, end = initPrefix(s, i)
						changed = true
					}
					buf = append(buf, (hi<<4)|lo)
					start = append(start, i)
					end = append(end, i+3)
					i += 3
					continue
				}
			}
		}
		if plusAsSpace && s[i] == '+' {
			if !changed {
				buf, start, end = initPrefix(s, i)
				changed = true
			}
			buf = append(buf, ' ')
			start = append(start, i)
			end = append(end, i+1)
			i++
			continue
		}
		if changed {
			buf = append(buf, s[i])
			start = append(start, i)
			end = append(end, i+1)
		}
		i++
	}
	if !changed {
		return textView{decoded: s}
	}
	return textView{decoded: string(buf), start: start, end: end}
}

func decodeJSONEscapeView(s string) textView {
	var buf []byte
	var start []int
	var end []int
	changed := false
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '"', '/', '\\':
				if !changed {
					buf, start, end = initPrefix(s, i)
					changed = true
				}
				buf = append(buf, s[i+1])
				start = append(start, i)
				end = append(end, i+2)
				i += 2
				continue
			case 'b', 'f', 'n', 'r', 't':
				var ch byte
				switch s[i+1] {
				case 'b':
					ch = '\b'
				case 'f':
					ch = '\f'
				case 'n':
					ch = '\n'
				case 'r':
					ch = '\r'
				case 't':
					ch = '\t'
				}
				if !changed {
					buf, start, end = initPrefix(s, i)
					changed = true
				}
				buf = append(buf, ch)
				start = append(start, i)
				end = append(end, i+2)
				i += 2
				continue
			case 'u':
				if i+6 <= len(s) {
					if r1, ok := parseHex4(s[i+2 : i+6]); ok {
						r := rune(r1)
						endIdx := i + 6
						if utf16.IsSurrogate(r) && i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
							if r2, ok2 := parseHex4(s[i+8 : i+12]); ok2 {
								if combined := utf16.DecodeRune(r, rune(r2)); combined != unicode.ReplacementChar {
									r = combined
									endIdx = i + 12
								}
							}
						}
						if !changed {
							buf, start, end = initPrefix(s, i)
							changed = true
						}
						var tmp [utf8.UTFMax]byte
						n := utf8.EncodeRune(tmp[:], r)
						for k := 0; k < n; k++ {
							buf = append(buf, tmp[k])
							start = append(start, i)
							end = append(end, endIdx)
						}
						i = endIdx
						continue
					}
				}
			}
		}
		if changed {
			buf = append(buf, s[i])
			start = append(start, i)
			end = append(end, i+1)
		}
		i++
	}
	if !changed {
		return textView{decoded: s}
	}
	return textView{decoded: string(buf), start: start, end: end}
}

func decodeHTMLView(s string) textView {
	var buf []byte
	var start []int
	var end []int
	changed := false
	for i := 0; i < len(s); {
		if s[i] == '&' {
			limit := i + 16
			if limit > len(s) {
				limit = len(s)
			}
			semi := strings.IndexByte(s[i+1:limit], ';')
			if semi > 0 {
				endIdx := i + 1 + semi + 1
				ent := s[i:endIdx]
				if unesc := html.UnescapeString(ent); unesc != ent {
					if !changed {
						buf, start, end = initPrefix(s, i)
						changed = true
					}
					for k := 0; k < len(unesc); k++ {
						buf = append(buf, unesc[k])
						start = append(start, i)
						end = append(end, endIdx)
					}
					i = endIdx
					continue
				}
			}
		}
		if changed {
			buf = append(buf, s[i])
			start = append(start, i)
			end = append(end, i+1)
		}
		i++
	}
	if !changed {
		return textView{decoded: s}
	}
	return textView{decoded: string(buf), start: start, end: end}
}

func initPrefix(s string, n int) ([]byte, []int, []int) {
	buf := make([]byte, n, len(s))
	start := make([]int, n, len(s))
	end := make([]int, n, len(s))
	copy(buf, s[:n])
	for i := 0; i < n; i++ {
		start[i] = i
		end[i] = i + 1
	}
	return buf, start, end
}

func fromHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseHex4(s string) (uint16, bool) {
	if len(s) != 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		d, ok := fromHex(s[i])
		if !ok {
			return 0, false
		}
		v = (v << 4) | uint16(d)
	}
	return v, true
}
