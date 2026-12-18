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

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	// redactedPlaceholder replaces masked secrets and reflected request inputs
	// in Cloud.ru API error responses.
	redactedPlaceholder = "[REDACTED]"

	// Fail-closed response body placeholders (EN/RU) returned when a body cannot
	// be safely sanitized in place (short active secret present, ambiguous JSON
	// with duplicate keys, oversized/incomplete body, or parser budget hit).
	bodyRedactedEN      = "[response body redacted]"
	bodyRedactedRU      = "[тело ответа скрыто]"
	bodyOmittedLargeEN  = "[response body omitted: too large]"
	bodyOmittedLargeRU  = "[тело ответа опущено: превышен лимит размера]"
	bodyOmittedIncompEN = "[response body omitted: incomplete read]"
	bodyOmittedIncompRU = "[тело ответа опущено: неполное чтение]"
	bodyOmittedAmbigEN  = "[response body omitted: ambiguous JSON]"
	bodyOmittedAmbigRU  = "[тело ответа опущено: неоднозначный JSON]"
	bodyOmittedGenEN    = "[response body omitted]"
	bodyOmittedGenRU    = "[тело ответа опущено]"

	// minExactSecretLen is the unified minimum length for exact substring
	// masking of active secrets (both env variables and registered/pinned
	// credentials). Shorter active secrets (1..5 bytes) trigger fail-closed
	// body redaction if reflected in raw/URL/JSON/XML views.
	minExactSecretLen = 6

	// minHeaderSecretPrefix is the minimum leading prefix length of an active
	// non-UUID secret that causes an untrusted non-UUID response header value
	// (such as X-Request-Id) to be rejected fail-closed.
	minHeaderSecretPrefix = 8

	// maxRegisteredSecrets bounds memory for ephemeral tokens rotated in
	// long-running processes.
	maxRegisteredSecrets = 1024

	// maxPinnedSecrets bounds memory for long-lived client/profile/config
	// secrets kept separately from ephemeral token rotation.
	maxPinnedSecrets = 256

	// maxShortSecrets bounds memory for very short (1..5 byte) active secrets.
	maxShortSecrets = 64

	// maxSanitizeBodyBytes caps response body size processed by SanitizeCloudBody.
	// Larger bodies are omitted fail-closed so truncated or adversarial inputs
	// cannot cause unbounded CPU/memory usage or leak partial secrets.
	maxSanitizeBodyBytes = 64 << 10

	// Parser and extraction budgets guard against adversarial nesting, token
	// floods, and quadratic rescans.
	maxJSONParseDepth    = 64
	maxJSONTokens        = 16384
	maxNestedJSONDepth   = 4
	maxExtractedSecrets  = 64
	maxEmbeddedJSONSteps = 128
)

var (
	processSecretsMu sync.RWMutex

	// Ephemeral tokens (FIFO up to maxRegisteredSecrets).
	processSecrets    []string
	processSecretsSet = map[string]struct{}{}

	// Long-lived client/profile/config secrets (never evicted by ephemeral rotation).
	pinnedSecrets    []string
	pinnedSecretsSet = map[string]struct{}{}

	// Very short (1..5 byte) ephemeral and pinned active secrets.
	shortProcessSecrets    []string
	shortProcessSecretsSet = map[string]struct{}{}
	pinnedShortSecrets     []string
	pinnedShortSecretsSet  = map[string]struct{}{}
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
	"secret-key":                           true,
	"access_key":                           true,
	"accesskey":                            true,
	"access-key":                           true,
	"api_secret":                           true,
	"apisecret":                            true,
	"api_key":                              true,
	"apikey":                               true,
	"private_key":                          true,
	"privatekey":                           true,
	"private-key":                          true,
	"x-api-key":                            true,
	"x_api_key":                            true,
	"api-key":                              true,
	"client-key-data":                      true,
	"client_key_data":                      true,
	"clientkeydata":                        true,
	"client-certificate-data":              true,
	"client_certificate_data":              true,
	"clientcertificatedata":                true,
	"certificate-authority-data":           true,
	"certificate_authority_data":           true,
	"certificateauthoritydata":             true,
	"password":                             true,
	"passwd":                               true,
	"pwd":                                  true,
	"passphrase":                           true,
	"secret":                               true,
	"token":                                true,
	"auth_token":                           true,
	"authtoken":                            true,
	"session_token":                        true,
	"sessiontoken":                         true,
}

// OmittedBodyTooLarge returns the localized fail-closed placeholder used when
// an error response body exceeds the safe read limit.
func OmittedBodyTooLarge() string { return i18n.T(bodyOmittedLargeEN, bodyOmittedLargeRU) }

// OmittedBodyIncomplete returns the localized fail-closed placeholder used when
// reading an error response body fails or ends prematurely.
func OmittedBodyIncomplete() string { return i18n.T(bodyOmittedIncompEN, bodyOmittedIncompRU) }

func bodyRedacted() string         { return i18n.T(bodyRedactedEN, bodyRedactedRU) }
func bodyOmittedAmbiguous() string { return i18n.T(bodyOmittedAmbigEN, bodyOmittedAmbigRU) }
func bodyOmittedOther() string     { return i18n.T(bodyOmittedGenEN, bodyOmittedGenRU) }

// RedactedBody returns the localized fail-closed placeholder used when an error
// response body cannot be safely displayed without risking credential leakage.
func RedactedBody() string { return bodyRedacted() }

// IsBodyRedacted reports whether s is the fail-closed body-redacted
// placeholder produced when a short active secret appears in a response body.
func IsBodyRedacted(s string) bool {
	return s == bodyRedactedEN || s == bodyRedactedRU
}

// IsUUID reports whether s is a standard 36-character UUID.
func IsUUID(s string) bool {
	return headerUUIDRe.MatchString(s)
}

// IsOmittedBody reports whether s is one of the fail-closed response body
// placeholders produced by the error sanitizer (in either CLI language).
func IsOmittedBody(s string) bool {
	switch s {
	case bodyRedactedEN, bodyRedactedRU,
		bodyOmittedLargeEN, bodyOmittedLargeRU,
		bodyOmittedIncompEN, bodyOmittedIncompRU,
		bodyOmittedAmbigEN, bodyOmittedAmbigRU,
		bodyOmittedGenEN, bodyOmittedGenRU:
		return true
	}
	return false
}

// RegisterProcessSecret adds an ephemeral token or credential to the
// process-wide registry masked by SanitizeCloudBody. Values >= 6 bytes are
// masked by exact substitution across encodings; shorter values (1..5 bytes)
// trigger fail-closed body redaction if reflected in an error response.
func RegisterProcessSecret(secret string) {
	s := strings.TrimSpace(secret)
	if s == "" || s == redactedPlaceholder || IsOmittedBody(s) {
		return
	}
	processSecretsMu.Lock()
	defer processSecretsMu.Unlock()
	if len(s) < minExactSecretLen {
		addBoundedFIFO(&shortProcessSecrets, shortProcessSecretsSet, s, maxShortSecrets)
		return
	}
	addBoundedFIFO(&processSecrets, processSecretsSet, s, maxRegisteredSecrets)
}

// PinProcessSecret records a long-lived active credential (profile/config/IAM/
// S3 secret) in a pinned set that is never evicted by ephemeral token rotation
// via RegisterProcessSecret.
func PinProcessSecret(secret string) {
	s := strings.TrimSpace(secret)
	if s == "" || s == redactedPlaceholder || IsOmittedBody(s) {
		return
	}
	processSecretsMu.Lock()
	defer processSecretsMu.Unlock()
	if len(s) < minExactSecretLen {
		addBoundedFIFO(&pinnedShortSecrets, pinnedShortSecretsSet, s, maxShortSecrets)
		return
	}
	addBoundedFIFO(&pinnedSecrets, pinnedSecretsSet, s, maxPinnedSecrets)
}

func addBoundedFIFO(list *[]string, set map[string]struct{}, val string, limit int) {
	if _, exists := set[val]; exists {
		for i, item := range *list {
			if item == val {
				if i < len(*list)-1 {
					copy((*list)[i:], (*list)[i+1:])
					(*list)[len(*list)-1] = val
				}
				break
			}
		}
		return
	}
	if len(*list) >= limit {
		evict := (*list)[0]
		copy(*list, (*list)[1:])
		*list = (*list)[:len(*list)-1]
		delete(set, evict)
	}
	*list = append(*list, val)
	set[val] = struct{}{}
}

const secretPairKeys = `CLOUDRU_SECRET|CLOUDRU_KEY_SECRET|CLOUDRU_API_KEY|CLOUDRU_ACCESS_TOKEN|CLOUDRU_S3_SECRET_KEY|EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET|MCP_BEARER_TOKEN|` +
	`client_secret|clientSecret|access_token|accessToken|refresh_token|refreshToken|id_token|idToken|bearer_token|bearerToken|` +
	`secret_key|secretKey|secret-key|access_key|accessKey|access-key|api_secret|apiSecret|api_key|apiKey|api-key|private_key|privateKey|private-key|x-api-key|x_api_key|` +
	`client-key-data|client_key_data|clientKeyData|client-certificate-data|client_certificate_data|clientCertificateData|certificate-authority-data|certificate_authority_data|certificateAuthorityData`

// secretAssignKeys are generic credential parameter names matched on explicit
// "=" assignments (password=..., secret=..., token=...) and non-prose ":"
// assignments (password: <val>, token: <val>, secret: <val>) so ordinary
// English prose (e.g. "invalid Bearer token: expired") remains untouched.
const secretAssignKeys = `password|passwd|pwd|passphrase|secret|token|auth_token|authToken|session_token|sessionToken`

const secretJSONKeys = secretPairKeys + `|` + secretAssignKeys

var (
	// JSON "authorization": "..." (plain and escaped).
	authJSONRe        = regexp.MustCompile(`(?i)("(?:proxy-)?authorization"\s*:\s*")((?:\\.|[^"\\])*)(")`)
	authJSONEscapedRe = regexp.MustCompile(`(?i)(\\"(?:proxy-)?authorization\\"\s*:\s*\\")([^\\"]*)(\\")`)

	// HTTP header Authorization: ... (single-pass across SigV4, scheme+token, bare value).
	// Raw variant handles JSON-escaped sequences (e.g. \" and \/) without stopping early,
	// while stopping at an unescaped JSON closing quote.
	authHeaderRawRe     = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization[ \t]*:[ \t]*)(?:(AWS4-HMAC-SHA256)[ \t]+(?:\[REDACTED\]|(?:\\.|[^\r\n"'}\]])+)|(Bearer|Basic|Token|Digest)[ \t]+(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;}\])<>\\])+)|(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;}\])<>\\])+))`)
	authHeaderDecodedRe = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization[ \t]*:[ \t]*)(?:(AWS4-HMAC-SHA256)[ \t]+(?:\[REDACTED\]|[^\r\n"'}\]]+)|(Bearer|Basic|Token|Digest)[ \t]+(\[REDACTED\]|[^\s\x00-\x1f\x7f',;}\])<>]+)|(\[REDACTED\]|[^\s\x00-\x1f\x7f',;}\])<>]+))`)

	// Standalone Bearer <token> outside an Authorization header.
	bearerTokenRawRe     = regexp.MustCompile(`(?i)\bBearer[ \t]+(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;}\])<>\\])+)`)
	bearerTokenDecodedRe = regexp.MustCompile(`(?i)\bBearer[ \t]+(\[REDACTED\]|[^\s\x00-\x1f\x7f',;}\])<>]+)`)

	// JWT-like tokens (3-segment eyJ... or truncated 2-segment eyJ....eyJ...).
	jwtLikeRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_+/=-]{4,}\.(?:eyJ[A-Za-z0-9_+/=-]{4,}(?:\.[A-Za-z0-9_+/=-]*)?|[A-Za-z0-9_+/=-]{4,}\.[A-Za-z0-9_+/=-]+)`)

	// Match boundaries only: private key data can be multiline or truncated.
	privateKeyBoundaryRe = regexp.MustCompile(`-----(?:BEGIN|END) (?:[[:alnum:]]+[ -])*PRIVATE KEY(?:[ -][[:alnum:]]+)*-----`)

	// Known secret key-value pairs in JSON and text.
	secretJSONRe          = regexp.MustCompile(`(?i)("(?:` + secretJSONKeys + `)"\s*:\s*")((?:\\.|[^"\\])*)(")`)
	secretJSONEscapedRe   = regexp.MustCompile(`(?i)(\\"(?:` + secretJSONKeys + `)\\"\s*:\s*\\")([^\\"]*)(\\")`)
	secretPairRawRe       = regexp.MustCompile(`(?i)\b(` + secretPairKeys + `)([ \t]*=[ \t]*|[ \t]*:[ \t]*)(?:"((?:\\.|[^"\\])*)"|'([^']*)'|(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;&}\])<>\\])+))`)
	secretPairDecodedRe   = regexp.MustCompile(`(?i)\b(` + secretPairKeys + `)([ \t]*=[ \t]*|[ \t]*:[ \t]*)(?:"([^"]*)"|'([^']*)'|(\[REDACTED\]|[^\s\x00-\x1f\x7f',;&}\])<>]+))`)
	secretAssignRawRe     = regexp.MustCompile(`(?i)\b(` + secretAssignKeys + `)([ \t]*=[ \t]*)(?:"((?:\\.|[^"\\])*)"|'([^']*)'|(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;&}\])<>\\])+))`)
	secretAssignDecodedRe = regexp.MustCompile(`(?i)\b(` + secretAssignKeys + `)([ \t]*=[ \t]*)(?:"([^"]*)"|'([^']*)'|(\[REDACTED\]|[^\s\x00-\x1f\x7f',;&}\])<>]+))`)
	secretColonRawRe      = regexp.MustCompile(`(?i)\b(` + secretAssignKeys + `)([ \t]*:[ \t]*)(?:"((?:\\.|[^"\\])*)"|'([^']*)'|(\[REDACTED\]|(?:\\.|[^\s\x00-\x1f\x7f"',;&}\])<>\\])+))`)
	secretColonDecodedRe  = regexp.MustCompile(`(?i)\b(` + secretAssignKeys + `)([ \t]*:[ \t]*)(?:"([^"]*)"|'([^']*)'|(\[REDACTED\]|[^\s\x00-\x1f\x7f',;&}\])<>]+))`)

	// Fallback scanner for truncated JSON validation payloads with detail[].input.
	detailArrayStartRe = regexp.MustCompile(`(?i)"detail"\s*:\s*\[`)
	inputKeyRe         = regexp.MustCompile(`(?i)("input"\s*:\s*)`)

	// Standard UUID format used to avoid false positives on valid request IDs
	// when checking leading secret prefixes in response metadata headers.
	headerUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// bearerProseWords are ordinary English words that follow "Bearer " in error
// prose ("invalid Bearer token", "Bearer authentication required") and are not
// reflected token values.
var bearerProseWords = map[string]bool{
	"bearer":         true,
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

// secretColonProseWords are ordinary prose words that follow "token:",
// "password:", or "secret:" in error descriptions ("invalid Bearer token:
// expired") and are not reflected credential values.
var secretColonProseWords = map[string]bool{
	"expired":      true,
	"invalid":      true,
	"missing":      true,
	"required":     true,
	"denied":       true,
	"empty":        true,
	"failed":       true,
	"mismatch":     true,
	"rejected":     true,
	"revoked":      true,
	"unknown":      true,
	"unsupported":  true,
	"not":          true,
	"is":           true,
	"was":          true,
	"must":         true,
	"cannot":       true,
	"none":         true,
	"null":         true,
	"true":         true,
	"false":        true,
	"ok":           true,
	"error":        true,
	"unauthorized": true,
	"forbidden":    true,
}

type jsonParseStatus int

const (
	jsonParseInvalid jsonParseStatus = iota
	jsonParseOK
	jsonParseAmbiguous
	jsonParseBudgetExceeded
)

// SanitizeCloudBody removes reflected credentials, tokens and validation input
// payloads from a Cloud.ru HTTP error response body while preserving error
// structure, status context, and ordinary non-secret messages.
func SanitizeCloudBody(body string) string {
	return sanitizeCloudBody(body, nil)
}

// SanitizeCloudBodyWithExtra sanitizes body using both the process secret
// registry and caller-supplied active secrets (for example, an S3 client's own
// SecretKey so active clients are never affected by global registry limits).
func SanitizeCloudBodyWithExtra(body string, extraSecrets ...string) string {
	return sanitizeCloudBody(body, extraSecrets)
}

// CanMaskExactSecret reports whether a candidate is long enough to mask
// copies in place. Always supply active credentials, even when shorter:
// their presence must suppress the entire body.
func CanMaskExactSecret(s string) bool {
	return len(strings.TrimSpace(s)) >= minExactSecretLen
}

// SanitizeCloudRecord applies the body limits and masking rules to one
// record at a time. A large catalogue must not exhaust a single record's
// budget. On failure the caller gets a zero value, never the original data.
func SanitizeCloudRecord[T any](record T, extraSecrets ...string) (T, bool) {
	var zero T
	data, err := json.Marshal(record)
	if err != nil {
		return zero, false
	}
	clean := SanitizeCloudBodyWithExtra(string(data), extraSecrets...)
	var out T
	if IsOmittedBody(clean) || json.Unmarshal([]byte(clean), &out) != nil {
		return zero, false
	}
	return out, true
}

// HasCloudErrors distinguishes an empty JSON errors field from a refusal.
// Unknown non-null shapes cannot establish success.
func HasCloudErrors(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return len(v) != 0
	case map[string]any:
		return len(v) != 0
	default:
		return true
	}
}

// SanitizeCloudReceipt masks secrets in an untyped operation or create
// response, including copies of the same secret outside its original field.
// When the sanitizer cannot safely return the body, retain only the safe
// identity and completion signals. Never turn a hidden error into success.
func SanitizeCloudReceipt(m map[string]any, extraSecrets ...string) map[string]any {
	if out, ok := SanitizeCloudRecord(m, extraSecrets...); ok {
		return out
	}
	out := map[string]any{}
	if id := safeReceiptID(m["id"], extraSecrets...); id != "" {
		out["id"] = id
	}
	if done, ok := m["done"].(bool); ok {
		out["done"] = done
	}
	if m["error"] != nil {
		out["error"] = bodyRedacted()
	}
	if HasCloudErrors(m["errors"]) {
		out["errors"] = bodyRedacted()
	}
	return out
}

// A receipt omitted from the output may still identify a real resource.
// Only a UUID that does not reflect an active credential is safe to keep.
func safeReceiptID(value any, extraSecrets ...string) string {
	raw, _ := value.(string)
	id := strings.TrimSpace(raw)
	if !IsUUID(id) || EchoesActiveSecret(raw, extraSecrets...) {
		return ""
	}
	return id
}

// ContainsActiveSecret reports whether val contains an active secret (pinned,
// ephemeral, environment, or caller-supplied) or its body-level prefix anchor.
// Unlike EchoesActiveSecret, it does not trigger on generic credential patterns
// (such as unrelated Bearer/password placeholders) or short header-only prefix
// probes, so callers can apply full fail-closed body redaction only when an
// active secret is reflected in a response payload.
func ContainsActiveSecret(val string, extraSecrets ...string) bool {
	return containsActiveSecret(val, false, extraSecrets)
}

func containsActiveSecret(val string, headerMode bool, extraSecrets []string) bool {
	if val == "" {
		return false
	}
	baseSecrets, shortSecrets := collectBaseSecrets(extraSecrets)
	isUUID := headerUUIDRe.MatchString(strings.TrimSpace(val))
	if len(shortSecrets) > 0 {
		if containsAnyShortSecret(val, shortSecrets) {
			return true
		}
		if headerMode {
			lowVal := strings.ToLower(val)
			for _, sec := range shortSecrets {
				if strings.EqualFold(val, sec) {
					return true
				}
				if !isUUID && len(sec) >= 2 && strings.Contains(lowVal, strings.ToLower(sec)) {
					return true
				}
			}
		}
	}
	views := buildTextViews(val)
	checkSecret := func(sec string, allowPrefix bool) bool {
		lowSec := strings.ToLower(sec)
		secIsUUID := headerUUIDRe.MatchString(lowSec)
		prefixAnchor := secretPrefixAnchorLen(len(lowSec))
		if headerMode && !isUUID && !secIsUUID && (prefixAnchor == 0 || prefixAnchor > minHeaderSecretPrefix) {
			prefixAnchor = minHeaderSecretPrefix
		}
		for _, v := range views {
			lowView := strings.ToLower(v.decoded)
			if lowView == "" {
				continue
			}
			if strings.Contains(lowView, lowSec) {
				return true
			}
			if headerMode && allowPrefix && len(lowView) >= minExactSecretLen && strings.Contains(lowSec, lowView) {
				return true
			}
			if headerMode && allowPrefix && prefixAnchor > 0 && len(lowSec) >= prefixAnchor && strings.Contains(lowView, lowSec[:prefixAnchor]) {
				return true
			}
		}
		return false
	}
	for _, sec := range baseSecrets.withPrefix {
		if checkSecret(sec, true) {
			return true
		}
	}
	for _, sec := range baseSecrets.exactOnly {
		if checkSecret(sec, false) {
			return true
		}
	}
	return false
}

// EchoesActiveSecret reports whether val contains, is a substring/prefix of,
// or carries a leading prefix of any active secret (pinned, ephemeral,
// environment, or caller-supplied), or matches credential patterns (such as
// JWTs or Bearer tokens). Ordinary non-secret request IDs (such as random
// UUIDs) return false so they remain visible for support diagnostics.
func EchoesActiveSecret(val string, extraSecrets ...string) bool {
	if val == "" {
		return false
	}
	if containsActiveSecret(val, true, extraSecrets) {
		return true
	}
	return SanitizeCloudBodyWithExtra(val, extraSecrets...) != val
}

// SanitizeCloudIdentifier sanitizes a cloud-supplied identifier (such as an
// operation ID or resource ID) while preserving ordinary non-secret UUIDs
// that do not echo active secrets or their significant prefixes.
func SanitizeCloudIdentifier(val string, extraSecrets ...string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return ""
	}
	if headerUUIDRe.MatchString(trimmed) {
		if EchoesActiveSecret(trimmed, extraSecrets...) {
			return redactedPlaceholder
		}
		return trimmed
	}
	clean := SanitizeCloudBodyWithExtra(trimmed, extraSecrets...)
	if IsOmittedBody(clean) || EchoesActiveSecret(clean, extraSecrets...) {
		return redactedPlaceholder
	}
	return clean
}

func sanitizeCloudBody(body string, extraSecrets []string) string {
	if body == "" || IsOmittedBody(body) {
		return body
	}
	if len(body) > maxSanitizeBodyBytes {
		return OmittedBodyTooLarge()
	}

	baseSecrets, shortSecrets := collectBaseSecrets(extraSecrets)
	if len(shortSecrets) > 0 && containsAnyShortSecret(body, shortSecrets) {
		return bodyRedacted()
	}
	baseSecrets.anchorGroups = buildPrefixAnchorGroups(baseSecrets.withPrefix)

	// Structured JSON path: stream-decode with duplicate-key detection and
	// token/depth budgets so JSON escapes are normalized and ambiguous objects
	// fail closed instead of returning raw bytes.
	trimmed := strings.TrimSpace(body)
	val, status := decodeSingleJSONStrict(trimmed)
	switch status {
	case jsonParseAmbiguous:
		return bodyOmittedAmbiguous()
	case jsonParseBudgetExceeded:
		return bodyOmittedOther()
	case jsonParseOK:
		ephemeral, overflow := collectJSONBodySecrets(val, 0)
		if overflow {
			return bodyOmittedOther()
		}
		secrets := mergeSecretSet(baseSecrets, ephemeral)
		if sanitizeJSONNode(val, secrets, 0) {
			if out, err := marshalCompactJSON(val); err == nil {
				return out
			}
			return bodyOmittedOther()
		}
		return body
	}

	// Non-JSON / embedded JSON / truncated JSON / XML / plain text path.
	s, failClosed := redactDetailInput(body, 0)
	if failClosed != "" {
		return failClosed
	}
	ephemeral, overflow := extractTextSecrets(s, false)
	if overflow {
		return bodyOmittedOther()
	}
	secrets := mergeSecretSet(baseSecrets, ephemeral)
	return sanitizeText(s, secrets, false)
}

func containsAnyShortSecret(s string, shortSecrets []string) bool {
	views := buildTextViews(s)
	for _, v := range views {
		for _, sec := range shortSecrets {
			if len(sec) == 0 || len(sec) > len(v.decoded) {
				continue
			}
			if strings.Contains(v.decoded, sec) {
				return true
			}
		}
	}
	return false
}

func collectJSONBodySecrets(v any, nestedDepth int) ([]string, bool) {
	seen := map[string]struct{}{}
	overflow := false
	add := func(cand string) {
		addExtractedSecret(seen, cand, &overflow)
	}
	var walk func(node any, depth int)
	walk = func(node any, depth int) {
		if overflow {
			return
		}
		switch x := node.(type) {
		case map[string]any:
			for k, val := range x {
				if overflow {
					return
				}
				low := strings.ToLower(k)
				switch tv := val.(type) {
				case string:
					if low == "authorization" || low == "proxy-authorization" {
						trim := strings.TrimSpace(tv)
						if len(trim) > len("bearer ") && strings.EqualFold(trim[:7], "bearer ") {
							add(strings.TrimSpace(trim[7:]))
						} else {
							add(trim)
						}
					} else if secretJSONKeySet[low] {
						add(tv)
					}
					extractTextSecretsInto(tv, true, seen, &overflow, add)
					if !overflow && depth < maxNestedJSONDepth {
						if trimmed := strings.TrimSpace(tv); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
							if nv, st := decodeSingleJSONStrict(trimmed); st == jsonParseOK {
								walk(nv, depth+1)
							}
						}
					}
				case json.Number:
					if low == "authorization" || low == "proxy-authorization" || secretJSONKeySet[low] {
						add(tv.String())
					}
				default:
					walk(val, depth)
				}
			}
		case []any:
			for _, elem := range x {
				if overflow {
					return
				}
				walk(elem, depth)
			}
		case string:
			extractTextSecretsInto(x, true, seen, &overflow, add)
			if !overflow && depth < maxNestedJSONDepth {
				if trimmed := strings.TrimSpace(x); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
					if nv, st := decodeSingleJSONStrict(trimmed); st == jsonParseOK {
						walk(nv, depth+1)
					}
				}
			}
		}
	}
	walk(v, nestedDepth)
	return sortedSecrets(seen), overflow
}

func sanitizeJSONNode(v any, secrets secretSet, nestedDepth int) bool {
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
				clean := sanitizeJSONFieldString(low, x, secrets, nestedDepth)
				if clean != x {
					newVal = clean
					valChanged = true
					changed = true
				}
			case json.Number:
				if low == "authorization" || low == "proxy-authorization" || secretJSONKeySet[low] || matchesSecretNumber(x, secrets) {
					newVal = redactedPlaceholder
					valChanged = true
					changed = true
				}
			default:
				if val != nil && (secretJSONKeySet[low] || low == "authorization" || low == "proxy-authorization") {
					newVal = redactedPlaceholder
					valChanged = true
					changed = true
				} else if sanitizeJSONNode(val, secrets, nestedDepth) {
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
				clean := sanitizeJSONStringValue(x, secrets, nestedDepth)
				if clean != x {
					node[i] = clean
					changed = true
				}
			case json.Number:
				if matchesSecretNumber(x, secrets) {
					node[i] = redactedPlaceholder
					changed = true
				}
			default:
				if sanitizeJSONNode(elem, secrets, nestedDepth) {
					changed = true
				}
			}
		}
	}
	return changed
}

func matchesSecretNumber(num json.Number, secrets secretSet) bool {
	s := num.String()
	if s == "" {
		return false
	}
	return maskSecretSpans(s, secrets) != s
}

func sanitizeJSONFieldString(lowKey, val string, secrets secretSet, nestedDepth int) string {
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
	return sanitizeJSONStringValue(val, secrets, nestedDepth)
}

func sanitizeJSONStringValue(val string, secrets secretSet, nestedDepth int) string {
	if val == "" || IsOmittedBody(val) {
		return val
	}
	trimmed := strings.TrimSpace(val)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if nestedDepth >= maxNestedJSONDepth {
			low := strings.ToLower(trimmed)
			if strings.Contains(low, "detail") && strings.Contains(low, "input") {
				return bodyOmittedOther()
			}
			if _, st := decodeSingleJSONStrict(trimmed); st != jsonParseInvalid {
				return bodyOmittedOther()
			}
			return sanitizeText(val, secrets, true)
		}
		nv, st := decodeSingleJSONStrict(trimmed)
		switch st {
		case jsonParseAmbiguous:
			return bodyOmittedAmbiguous()
		case jsonParseBudgetExceeded:
			return bodyOmittedOther()
		case jsonParseOK:
			if sanitizeJSONNode(nv, secrets, nestedDepth+1) {
				if out, err := marshalCompactJSON(nv); err == nil {
					return out
				}
				return bodyOmittedOther()
			}
			return sanitizeText(val, secrets, true)
		}
	}

	// Non-root or truncated nested JSON inside a JSON string (e.g. prefixed
	// upstream error carrying detail[].input).
	low := strings.ToLower(val)
	if strings.Contains(low, "detail") && strings.Contains(low, "input") {
		if nestedDepth >= maxNestedJSONDepth {
			return bodyOmittedOther()
		}
		s, failClosed := redactDetailInput(val, nestedDepth+1)
		if failClosed != "" {
			return failClosed
		}
		val = s
	}
	return sanitizeText(val, secrets, true)
}

func sanitizeText(s string, secrets secretSet, decodedJSON bool) string {
	if s == "" || IsOmittedBody(s) {
		return s
	}
	// First replace exact/encoded occurrences of known + extracted secrets and
	// JWTs across all decoded views before pattern-based masking, so secrets
	// containing special characters (e.g. quotes or slashes) are redacted in full.
	s = maskSecretSpans(s, secrets)
	if IsOmittedBody(s) {
		return s
	}
	s = maskAuthAndTokens(s, decodedJSON)
	s = maskSecretPairs(s, decodedJSON)
	return s
}

// redactDetailInput replaces detail[].input values in FastAPI/Pydantic-style
// validation error JSON with "[REDACTED]", keeping loc, type and msg intact.
// Non-matching JSON and plain text are returned untouched to preserve original
// formatting. If an ambiguous JSON object (duplicate keys) or parser budget
// exhaustion is encountered, failClosed is returned non-empty.
func redactDetailInput(body string, nestedDepth int) (string, string) {
	low := strings.ToLower(body)
	if !strings.Contains(low, "detail") || !strings.Contains(low, "input") {
		return body, ""
	}
	if nestedDepth > maxNestedJSONDepth {
		return "", bodyOmittedOther()
	}

	// Fast path: whole body is valid JSON.
	trimmed := strings.TrimSpace(body)
	val, status := decodeSingleJSONStrict(trimmed)
	switch status {
	case jsonParseAmbiguous:
		return "", bodyOmittedAmbiguous()
	case jsonParseBudgetExceeded:
		return "", bodyOmittedOther()
	case jsonParseOK:
		changed, failClosed := redactDetailInputValue(val, nestedDepth)
		if failClosed != "" {
			return "", failClosed
		}
		if changed {
			if out, err := marshalCompactJSON(val); err == nil {
				return out, ""
			}
			return "", bodyOmittedOther()
		}
		return body, ""
	}

	// Embedded JSON object(s) inside text (e.g. prefixed gateway error).
	if replaced, failClosed, ok := redactEmbeddedDetailJSON(body, nestedDepth); failClosed != "" {
		return "", failClosed
	} else if ok {
		return replaced, ""
	}

	// Truncated JSON fallback: if the body contains `"detail": [` and `"input":`,
	// replace every `"input"` value after `"detail": [` up to its end or EOF.
	if loc := detailArrayStartRe.FindStringIndex(body); loc != nil {
		return redactTruncatedDetailInputs(body, loc[1]), ""
	}
	return body, ""
}

func decodeSingleJSONStrict(s string) (any, jsonParseStatus) {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return nil, jsonParseInvalid
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	tokens := 0
	v, st := decodeJSONValueStrict(dec, 0, &tokens)
	if st != jsonParseOK {
		return nil, st
	}
	// Ensure no trailing non-whitespace tokens remain.
	if _, err := dec.Token(); err != io.EOF {
		return nil, jsonParseInvalid
	}
	return v, jsonParseOK
}

func decodeJSONValueStrict(dec *json.Decoder, depth int, tokens *int) (any, jsonParseStatus) {
	if depth > maxJSONParseDepth {
		return nil, jsonParseBudgetExceeded
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, jsonParseInvalid
	}
	*tokens++
	if *tokens > maxJSONTokens {
		return nil, jsonParseBudgetExceeded
	}
	switch d := tok.(type) {
	case json.Delim:
		switch d {
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, jsonParseInvalid
				}
				*tokens++
				if *tokens > maxJSONTokens {
					return nil, jsonParseBudgetExceeded
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, jsonParseInvalid
				}
				if _, dup := obj[key]; dup {
					return nil, jsonParseAmbiguous
				}
				val, st := decodeJSONValueStrict(dec, depth+1, tokens)
				if st != jsonParseOK {
					return nil, st
				}
				obj[key] = val
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return nil, jsonParseInvalid
			}
			*tokens++
			if *tokens > maxJSONTokens {
				return nil, jsonParseBudgetExceeded
			}
			return obj, jsonParseOK
		case '[':
			arr := make([]any, 0)
			for dec.More() {
				val, st := decodeJSONValueStrict(dec, depth+1, tokens)
				if st != jsonParseOK {
					return nil, st
				}
				arr = append(arr, val)
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return nil, jsonParseInvalid
			}
			*tokens++
			if *tokens > maxJSONTokens {
				return nil, jsonParseBudgetExceeded
			}
			return arr, jsonParseOK
		default:
			return nil, jsonParseInvalid
		}
	default:
		return tok, jsonParseOK
	}
}

func redactDetailInputValue(v any, nestedDepth int) (bool, string) {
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
			if str, ok := val.(string); ok {
				low := strings.ToLower(str)
				if strings.Contains(low, "detail") && strings.Contains(low, "input") {
					if nestedDepth >= maxNestedJSONDepth {
						node[k] = bodyOmittedOther()
						changed = true
						continue
					}
					clean, failClosed := redactDetailInput(str, nestedDepth+1)
					if failClosed != "" {
						node[k] = failClosed
						changed = true
					} else if clean != str {
						node[k] = clean
						changed = true
					}
				}
				continue
			}
			ch, failClosed := redactDetailInputValue(val, nestedDepth)
			if failClosed != "" {
				return false, failClosed
			}
			if ch {
				changed = true
			}
		}
	case []any:
		for i, elem := range node {
			if str, ok := elem.(string); ok {
				low := strings.ToLower(str)
				if strings.Contains(low, "detail") && strings.Contains(low, "input") {
					if nestedDepth >= maxNestedJSONDepth {
						node[i] = bodyOmittedOther()
						changed = true
						continue
					}
					clean, failClosed := redactDetailInput(str, nestedDepth+1)
					if failClosed != "" {
						node[i] = failClosed
						changed = true
					} else if clean != str {
						node[i] = clean
						changed = true
					}
				}
				continue
			}
			ch, failClosed := redactDetailInputValue(elem, nestedDepth)
			if failClosed != "" {
				return false, failClosed
			}
			if ch {
				changed = true
			}
		}
	}
	return changed, ""
}

func redactEmbeddedDetailJSON(body string, nestedDepth int) (string, string, bool) {
	var b strings.Builder
	last := 0
	modified := false
	steps := 0
	tokens := 0
	for i := 0; i < len(body); i++ {
		if body[i] != '{' {
			continue
		}
		steps++
		if steps > maxEmbeddedJSONSteps || tokens > maxJSONTokens {
			return "", bodyOmittedOther(), false
		}
		dec := json.NewDecoder(strings.NewReader(body[i:]))
		dec.UseNumber()
		v, st := decodeJSONValueStrict(dec, 0, &tokens)
		switch st {
		case jsonParseAmbiguous:
			return "", bodyOmittedAmbiguous(), false
		case jsonParseBudgetExceeded:
			return "", bodyOmittedOther(), false
		case jsonParseInvalid:
			continue
		}
		end := i + int(dec.InputOffset())
		if end <= i || end > len(body) {
			continue
		}
		ch, failClosed := redactDetailInputValue(v, nestedDepth)
		if failClosed != "" {
			return "", failClosed, false
		}
		if ch {
			if out, err := marshalCompactJSON(v); err == nil {
				b.WriteString(body[last:i])
				b.WriteString(out)
				last = end
				modified = true
			} else {
				return "", bodyOmittedOther(), false
			}
		}
		// Always advance strictly past the decoded object so overlapping
		// suffixes are never re-parsed quadratically.
		i = end - 1
	}
	if !modified {
		return body, "", false
	}
	b.WriteString(body[last:])
	return b.String(), "", true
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
	assignRe := secretAssignRawRe
	colonRe := secretColonRawRe
	if decodedJSON {
		pairRe = secretPairDecodedRe
		assignRe = secretAssignDecodedRe
		colonRe = secretColonDecodedRe
	}

	redactPairs := func(in string, re *regexp.Regexp, skipProse bool) string {
		return replaceSubmatchIndexes(in, re, func(in string, loc []int) string {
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
				if skipProse && secretColonProseWords[strings.TrimRight(strings.ToLower(val), ":.,;!?")] {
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
	}
	s = redactPairs(s, pairRe, false)
	s = redactPairs(s, assignRe, false)
	s = redactPairs(s, colonRe, true)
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
func extractTextSecrets(s string, decodedJSON bool) ([]string, bool) {
	seen := map[string]struct{}{}
	overflow := false
	extractTextSecretsInto(s, decodedJSON, seen, &overflow, func(cand string) {
		addExtractedSecret(seen, cand, &overflow)
	})
	return sortedSecrets(seen), overflow
}

func extractTextSecretsInto(s string, decodedJSON bool, seen map[string]struct{}, overflow *bool, add func(string)) {
	if s == "" || *overflow {
		return
	}
	authRe := authHeaderRawRe
	bearerRe := bearerTokenRawRe
	pairRe := secretPairRawRe
	assignRe := secretAssignRawRe
	colonRe := secretColonRawRe
	if decodedJSON {
		authRe = authHeaderDecodedRe
		bearerRe = bearerTokenDecodedRe
		pairRe = secretPairDecodedRe
		assignRe = secretAssignDecodedRe
		colonRe = secretColonDecodedRe
	}

	scan := func(text string, aRe, bRe, pRe, asRe, cRe *regexp.Regexp) {
		if *overflow {
			return
		}
		for _, m := range authJSONRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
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
			if *overflow {
				return
			}
			if len(m) == 6 {
				if m[4] != "" {
					add(m[4])
				} else if m[5] != "" {
					add(m[5])
				}
			}
		}
		for _, m := range bRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
			if len(m) == 2 {
				tok := m[1]
				if !bearerProseWords[strings.TrimRight(strings.ToLower(tok), ":.,;!?")] {
					add(tok)
				}
			}
		}
		for _, m := range jwtLikeRe.FindAllString(text, -1) {
			if *overflow {
				return
			}
			add(m)
		}
		for _, m := range secretJSONRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
			if len(m) == 4 {
				add(m[2])
			}
		}
		for _, m := range pRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
			if len(m) == 6 {
				for _, idx := range []int{3, 4, 5} {
					if m[idx] != "" {
						add(m[idx])
					}
				}
			}
		}
		for _, m := range asRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
			if len(m) == 6 {
				for _, idx := range []int{3, 4, 5} {
					if m[idx] != "" {
						add(m[idx])
					}
				}
			}
		}
		for _, m := range cRe.FindAllStringSubmatch(text, -1) {
			if *overflow {
				return
			}
			if len(m) == 6 {
				for _, idx := range []int{3, 4} {
					if m[idx] != "" {
						add(m[idx])
					}
				}
				if m[5] != "" && !secretColonProseWords[strings.TrimRight(strings.ToLower(m[5]), ":.,;!?")] {
					add(m[5])
				}
			}
		}
	}

	scan(s, authRe, bearerRe, pairRe, assignRe, colonRe)

	// Also scan HTML/XML-decoded and JSON-unescaped views so secrets extracted
	// from raw XML (&quot;) or raw JSON (\/, \", \uXXXX) are normalized to raw form.
	if !*overflow && strings.IndexByte(s, '&') >= 0 {
		if unesc := html.UnescapeString(s); unesc != s {
			scan(unesc, authHeaderDecodedRe, bearerTokenDecodedRe, secretPairDecodedRe, secretAssignDecodedRe, secretColonDecodedRe)
		}
	}
	if !*overflow && strings.IndexByte(s, '\\') >= 0 {
		if v := decodeJSONEscapeView(s); v.decoded != s {
			scan(v.decoded, authHeaderDecodedRe, bearerTokenDecodedRe, secretPairDecodedRe, secretAssignDecodedRe, secretColonDecodedRe)
		}
	}
}

func addExtractedSecret(seen map[string]struct{}, cand string, overflow *bool) {
	if *overflow {
		return
	}
	c := strings.TrimSpace(cand)
	if len(c) < minExactSecretLen || c == redactedPlaceholder || IsOmittedBody(c) {
		return
	}
	if strings.Contains(c, redactedPlaceholder) {
		return
	}
	if bearerProseWords[strings.TrimRight(strings.ToLower(c), ":.,;!?")] {
		return
	}
	insert := func(v string) {
		if *overflow || len(v) < minExactSecretLen || v == redactedPlaceholder || IsOmittedBody(v) {
			return
		}
		if _, exists := seen[v]; exists {
			return
		}
		if len(seen) >= maxExtractedSecrets {
			*overflow = true
			return
		}
		seen[v] = struct{}{}
	}
	insert(c)
	// Normalize common escaped forms back to canonical secret form so matching
	// views can locate every other representation of the same secret.
	if strings.IndexByte(c, '\\') >= 0 {
		if u := decodeJSONEscapeView(c).decoded; u != c {
			insert(u)
			if strings.IndexByte(u, '\\') >= 0 {
				if u2 := decodeJSONEscapeView(u).decoded; u2 != u {
					insert(u2)
				}
			}
		}
	}
	if strings.IndexByte(c, '&') >= 0 {
		if u := html.UnescapeString(c); u != c {
			insert(u)
		}
	}
	if strings.IndexByte(c, '%') >= 0 {
		if u := decodeURLView(c, false).decoded; u != c {
			insert(u)
		}
	}
}

// prefixAnchorGroup groups active secrets that share the same leading prefix
// anchor so each unique anchor is scanned once per decoded view and extended
// to the longest matching secret in O(log len(secrets)) time.
type prefixAnchorGroup struct {
	anchor  string
	secrets []string // sorted lexicographically
}

// secretSet groups secrets into active secrets eligible for truncated-prefix
// masking and exact-only secrets (short 6..7 byte secrets, extracted response
// tokens, or composite keyId:secret values whose leading keyId is not secret).
type secretSet struct {
	withPrefix   []string
	anchorGroups []prefixAnchorGroup
	exactOnly    []string
}

func buildPrefixAnchorGroups(withPrefix []string) []prefixAnchorGroup {
	if len(withPrefix) == 0 {
		return nil
	}
	idxByAnchor := make(map[string]int, min(len(withPrefix), 64))
	groups := make([]prefixAnchorGroup, 0, min(len(withPrefix), 64))
	for _, sec := range withPrefix {
		anchorLen := secretPrefixAnchorLen(len(sec))
		if anchorLen <= 0 {
			continue
		}
		anchor := sec[:anchorLen]
		if idx, ok := idxByAnchor[anchor]; ok {
			groups[idx].secrets = append(groups[idx].secrets, sec)
		} else {
			idxByAnchor[anchor] = len(groups)
			groups = append(groups, prefixAnchorGroup{
				anchor:  anchor,
				secrets: []string{sec},
			})
		}
	}
	for i := range groups {
		if len(groups[i].secrets) > 1 {
			sort.Strings(groups[i].secrets)
		}
	}
	return groups
}

// longestGroupPrefixMatch returns the longest common prefix length (>= anchorLen)
// between tail and any secret in sortedSecrets (which all share tail[:anchorLen]).
func longestGroupPrefixMatch(sortedSecrets []string, tail string, anchorLen int) int {
	lo, hi := 0, len(sortedSecrets)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if sortedSecrets[mid] < tail {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	best := anchorLen
	check := func(sec string) {
		matched := anchorLen
		for matched < len(tail) && matched < len(sec) && tail[matched] == sec[matched] {
			matched++
		}
		if matched > best {
			best = matched
		}
	}
	if lo < len(sortedSecrets) {
		check(sortedSecrets[lo])
	}
	if lo > 0 {
		check(sortedSecrets[lo-1])
	}
	return best
}

// secretPrefixAnchorLen returns the minimum leading prefix length of an active
// secret of length n bytes that triggers truncated-prefix redaction, or 0 when
// only exact matching applies (n < 8).
//
// For lengths 8..9 this masks n-1 (secret[:-1]); for 10..15 it masks prefixes
// from max(8, n-3) up to n-1; for >= 16 it masks any leading prefix of at
// least 12 bytes (such as 12..18-byte truncated tokens or secret[:-1]).
func secretPrefixAnchorLen(n int) int {
	switch {
	case n < 8:
		return 0
	case n <= 9:
		return n - 1
	case n <= 15:
		return max(8, n-3)
	default:
		return 12
	}
}

func collectBaseSecrets(extraSecrets []string) (base secretSet, short []string) {
	prefixSeen := map[string]struct{}{}
	exactOnlySeen := map[string]struct{}{}
	shortSeen := map[string]struct{}{}
	add := func(secret string, allowPrefix bool) {
		secret = strings.TrimSpace(secret)
		if secret == "" || secret == redactedPlaceholder || IsOmittedBody(secret) {
			return
		}
		if len(secret) < minExactSecretLen {
			shortSeen[secret] = struct{}{}
			return
		}
		if allowPrefix && secretPrefixAnchorLen(len(secret)) > 0 {
			prefixSeen[secret] = struct{}{}
			delete(exactOnlySeen, secret)
			return
		}
		if _, inPrefix := prefixSeen[secret]; !inPrefix {
			exactOnlySeen[secret] = struct{}{}
		}
	}

	processSecretsMu.RLock()
	for _, sec := range pinnedSecrets {
		add(sec, true)
	}
	for _, sec := range processSecrets {
		add(sec, true)
	}
	for _, sec := range pinnedShortSecrets {
		add(sec, true)
	}
	for _, sec := range shortProcessSecrets {
		add(sec, true)
	}
	processSecretsMu.RUnlock()

	for _, sec := range extraSecrets {
		add(sec, true)
	}

	for _, entry := range os.Environ() {
		name, val, ok := strings.Cut(entry, "=")
		if !ok || val == "" {
			continue
		}
		if secretEnvVarSet[name] {
			add(val, true)
			continue
		}
		if name == "CLOUDRU_API_KEY" {
			apiKey := strings.TrimSpace(val)
			if _, sec, ok := strings.Cut(apiKey, ":"); ok {
				add(apiKey, false)
				add(sec, true)
			} else {
				add(apiKey, true)
			}
		}
	}

	return secretSet{
		withPrefix: sortedSecrets(prefixSeen),
		exactOnly:  sortedSecrets(exactOnlySeen),
	}, sortedSecrets(shortSeen)
}

func mergeSecretSet(base secretSet, ephemeral []string) secretSet {
	if len(ephemeral) == 0 {
		return base
	}
	return secretSet{
		withPrefix:   base.withPrefix,
		anchorGroups: base.anchorGroups,
		exactOnly:    mergeSecrets(base.exactOnly, ephemeral),
	}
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

const (
	maxDirectSpans   = 256
	maxMaskScanSteps = 262144
)

type byteSpan struct {
	start int
	end   int
}

// spanCoverage records matched [start, end) ranges in s while bounding memory
// to O(len(s)) regardless of how many secrets or views produce duplicate hits.
type spanCoverage struct {
	textLen int
	spans   []byteSpan
	maxEnd  []int32
	hasHit  bool
}

func (c *spanCoverage) add(start, end int) bool {
	if end <= start || start < 0 || end > c.textLen {
		return true
	}
	c.hasHit = true
	if c.maxEnd != nil {
		if int32(end) > c.maxEnd[start] {
			c.maxEnd[start] = int32(end)
		}
		return true
	}
	if len(c.spans) < maxDirectSpans {
		c.spans = append(c.spans, byteSpan{start: start, end: end})
		return true
	}
	if c.textLen > maxSanitizeBodyBytes {
		return false
	}
	c.maxEnd = make([]int32, c.textLen)
	for _, sp := range c.spans {
		if int32(sp.end) > c.maxEnd[sp.start] {
			c.maxEnd[sp.start] = int32(sp.end)
		}
	}
	c.spans = nil
	if int32(end) > c.maxEnd[start] {
		c.maxEnd[start] = int32(end)
	}
	return true
}

func (c *spanCoverage) apply(s string) string {
	if !c.hasHit {
		return s
	}
	if c.maxEnd != nil {
		buf := make([]byte, 0, len(s))
		plainStart := 0
		i := 0
		for i < len(s) {
			end := int(c.maxEnd[i])
			if end <= i {
				i++
				continue
			}
			if i > plainStart {
				buf = append(buf, s[plainStart:i]...)
			}
			for j := i + 1; j < end; j++ {
				if int(c.maxEnd[j]) > end {
					end = int(c.maxEnd[j])
				}
			}
			buf = append(buf, redactedPlaceholder...)
			i = end
			plainStart = end
		}
		if plainStart < len(s) {
			buf = append(buf, s[plainStart:]...)
		}
		return string(buf)
	}

	sort.Slice(c.spans, func(i, j int) bool {
		if c.spans[i].start != c.spans[j].start {
			return c.spans[i].start < c.spans[j].start
		}
		return c.spans[i].end > c.spans[j].end
	})

	merged := c.spans[:0]
	for _, sp := range c.spans {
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

// addPrivateKeySpans scans boundaries once, without searching the remaining
// text afresh for each BEGIN. Only the matching END closes the masked range.
func (c *spanCoverage) addPrivateKeySpans(v textView) bool {
	if !strings.Contains(v.decoded, "-----BEGIN ") {
		return true
	}
	var start int
	var end string
	for _, loc := range privateKeyBoundaryRe.FindAllStringIndex(v.decoded, -1) {
		marker := v.decoded[loc[0]:loc[1]]
		if end == "" {
			if label, ok := strings.CutPrefix(marker, "-----BEGIN "); ok {
				start, end = loc[0], "-----END "+label
			}
		} else if marker == end {
			if !c.add(v.origRange(start, loc[1])) {
				return false
			}
			end = ""
		}
	}
	return end == "" || c.add(v.origRange(start, len(v.decoded)))
}

func maskSecretSpans(s string, secrets secretSet) string {
	views := buildTextViews(s)
	anchorGroups := secrets.anchorGroups
	if len(anchorGroups) == 0 && len(secrets.withPrefix) > 0 {
		anchorGroups = buildPrefixAnchorGroups(secrets.withPrefix)
	}
	cov := spanCoverage{textLen: len(s)}
	steps := 0

	addExactSpans := func(v textView, sec string, off int) bool {
		if len(sec) == 0 || len(sec) > len(v.decoded) {
			return true
		}
		for off <= len(v.decoded)-len(sec) {
			idx := strings.Index(v.decoded[off:], sec)
			if idx < 0 {
				break
			}
			steps++
			if steps > maxMaskScanSteps {
				return false
			}
			a := off + idx
			b := a + len(sec)
			os, oe := v.origRange(a, b)
			if !cov.add(os, oe) {
				return false
			}
			off = b
		}
		return true
	}

	for _, v := range views {
		if !cov.addPrivateKeySpans(v) {
			return bodyRedacted()
		}
		for _, g := range anchorGroups {
			anchor := g.anchor
			anchorLen := len(anchor)
			if anchorLen <= 0 || anchorLen > len(v.decoded) {
				continue
			}
			off := strings.Index(v.decoded, anchor)
			for off >= 0 && off <= len(v.decoded)-anchorLen {
				steps++
				if steps > maxMaskScanSteps {
					return bodyRedacted()
				}
				a := off
				matched := longestGroupPrefixMatch(g.secrets, v.decoded[a:], anchorLen)
				b := a + matched
				for b > a && b < len(v.decoded) && !utf8.RuneStart(v.decoded[b]) {
					b--
				}
				if b-a >= anchorLen {
					os, oe := v.origRange(a, b)
					if !cov.add(os, oe) {
						return bodyRedacted()
					}
				}
				// Advance past the match, or to the earliest self-overlapping
				// anchor starting inside (a, b) so full secrets with repeating
				// prefixes are never missed.
				nextSearchStart := b
				if b-a < anchorLen {
					nextSearchStart = a + 1
				} else if a+1 < b {
					overlapLimit := min(b+anchorLen-1, len(v.decoded))
					if overlapLimit-a-1 >= anchorLen {
						if idx := strings.Index(v.decoded[a+1:overlapLimit], anchor); idx >= 0 {
							nextSearchStart = a + 1 + idx
						}
					}
				}
				if nextSearchStart > len(v.decoded)-anchorLen {
					break
				}
				idx := strings.Index(v.decoded[nextSearchStart:], anchor)
				if idx < 0 {
					break
				}
				off = nextSearchStart + idx
			}
		}
		for _, sec := range secrets.exactOnly {
			if !addExactSpans(v, sec, 0) {
				return bodyRedacted()
			}
		}
		// Detect JWT-like tokens in every decoded view as well (e.g. %2E or \u0065
		// encoded JWTs reflected by services that never called IAM).
		for _, loc := range jwtLikeRe.FindAllStringIndex(v.decoded, -1) {
			os, oe := v.origRange(loc[0], loc[1])
			if !cov.add(os, oe) {
				return bodyRedacted()
			}
		}
	}

	return cov.apply(s)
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
