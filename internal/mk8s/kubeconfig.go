// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// DefaultOIDCTokenURL is the Cloud.ru IAM OIDC token endpoint the mk8s
// `cloudlogin` exec-plugin uses (client-credentials grant): the login
// table's (internal/auth).
const DefaultOIDCTokenURL = auth.OIDCTokenURL

// oidcClient sends the token request; tests replace its transport. No
// redirects: on 307/308 the client would POST the same body, with
// client_secret, to wherever the Location points.
var oidcClient = &http.Client{Timeout: 20 * time.Second, CheckRedirect: noRedirects, Transport: httpretry.UserAgent(nil)}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// FetchOIDCToken performs the same client-credentials exchange the Cloud.ru
// mk8s `cloudlogin get-token` plugin does, returning the JWT used as the
// kube-apiserver bearer token. Prefers id_token, falls back to access_token
// (they carry identical claims: iss=id.cloud.ru/auth/system, sub=serviceAccount).
func FetchOIDCToken(ctx context.Context, tokenURL, keyID, secret string) (string, error) {
	clierrors.PinProcessSecret(secret)
	// The URL comes from the cluster's kubeconfig, i.e. from an API
	// response, and the request carries the service account's secret: send
	// it only to Cloud.ru IAM over https.
	if !auth.TrustedOIDCURL(tokenURL) {
		tokenURL = DefaultOIDCTokenURL
	}
	// The exchange is idempotent: a transport error or a 5xx (the IAM
	// gateway answered 502 with an HTML page once in a live run, 18.10,
	// between exchanges that passed) is retried, as the IAM token exchange
	// is (internal/auth); a 4xx is final.
	delay := oidcRetryDelay
	for attempt := 1; ; attempt++ {
		tok, retryable, err := fetchOIDCTokenOnce(ctx, tokenURL, keyID, secret)
		if err == nil || !retryable || attempt == oidcAttempts || ctx.Err() != nil {
			return tok, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", err
		case <-timer.C:
		}
		delay *= 2
	}
}

// oidcAttempts and oidcRetryDelay bound the retries of the token exchange;
// tests shorten the delay.
const oidcAttempts = 3

var oidcRetryDelay = time.Second

// fetchOIDCTokenOnce sends one token request and reports whether a failure
// is worth retrying.
func fetchOIDCTokenOnce(ctx context.Context, tokenURL, keyID, secret string) (tok string, retryable bool, err error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {keyID},
		"client_secret": {secret},
	}
	// A token changes nothing in the cloud: not a write of the call.
	req, err := http.NewRequestWithContext(httpretry.NotAChange(ctx), http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := oidcClient.Do(req)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()
	data, _, err := httpretry.ReadAPIResponse(req, resp, 1<<20)
	if err != nil {
		return "", false, err
	}
	if resp.StatusCode != 200 {
		// Never copy the IAM error response body into user-facing diagnostics:
		// a failed exchange could reflect sensitive fields from the request or
		// token payload. Keep the HTTP status (for reason classification) and a
		// fixed localized explanation.
		return "", resp.StatusCode >= 500, fmt.Errorf(
			i18n.T("OIDC token HTTP %d: token exchange failed", "токен OIDC HTTP %d: не удалось обменять токен"),
			resp.StatusCode,
		)
	}
	var r struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", false, fmt.Errorf(i18n.T("parse oidc token: %w", "разбор токена oidc: %w"), err)
	}
	if r.IDToken != "" {
		clierrors.RegisterProcessSecret(r.IDToken)
		return r.IDToken, false, nil
	}
	if r.AccessToken != "" {
		clierrors.RegisterProcessSecret(r.AccessToken)
		return r.AccessToken, false, nil
	}
	return "", false, errors.New(i18n.T("OIDC response had no id_token/access_token", "в ответе OIDC нет id_token или access_token"))
}

// OIDCURLFromKubeconfig pulls the --iam-url from the kubeconfig's exec-auth
// block (so we hit the exact endpoint the cluster expects); returns "" if absent.
func OIDCURLFromKubeconfig(raw string) string {
	var kc map[string]any
	if yaml.Unmarshal([]byte(raw), &kc) != nil {
		return ""
	}
	users, _ := kc["users"].([]any)
	for _, u := range users {
		um, _ := u.(map[string]any)
		user, _ := um["user"].(map[string]any)
		exec, _ := user["exec"].(map[string]any)
		args, _ := exec["args"].([]any)
		for _, a := range args {
			if s, _ := a.(string); strings.HasPrefix(s, "--iam-url=") {
				return strings.TrimPrefix(s, "--iam-url=")
			}
		}
	}
	return ""
}

// EmbedToken rewrites the kubeconfig so users[].user carries a static bearer
// token instead of the `cloudlogin` exec plugin — making the kubeconfig work
// with a plain kubectl/helm that doesn't have cloudlogin installed.
func EmbedToken(raw, token string) (string, error) {
	var kc map[string]any
	if err := yaml.Unmarshal([]byte(raw), &kc); err != nil {
		return "", err
	}
	users, ok := kc["users"].([]any)
	if !ok || len(users) == 0 {
		return "", fmt.Errorf("%s", i18n.T("kubeconfig has no users to rewrite", "в kubeconfig нет пользователей для перезаписи"))
	}
	for _, u := range users {
		if um, _ := u.(map[string]any); um != nil {
			um["user"] = map[string]any{"token": token}
		}
	}
	out, err := yaml.Marshal(kc)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

const kubeconfigRedacted = "[REDACTED]"

func normalizeCredKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for _, r := range strings.ToLower(strings.TrimSpace(k)) {
		if r == '-' || r == '_' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isSensitiveKubeconfigKey(k string) bool {
	switch normalizeCredKey(k) {
	case "token", "idtoken", "refreshtoken", "accesstoken", "bearertoken",
		"authtoken", "servicetoken", "clienttoken", "sessiontoken",
		"password", "passwd", "passphrase",
		"clientkey", "clientkeydata", "clientcertificatedata",
		"clientsecret", "secret", "secretkey", "accesskey", "apikey",
		"privatekey", "authorization", "bearer", "cookie", "credentials":
		return true
	}
	return false
}

func isSensitiveExecKey(k string) bool {
	nk := normalizeCredKey(k)
	if nk == "" || nk == "iamurl" || nk == "kubeconfig" || nk == "namespace" || nk == "context" || nk == "cluster" {
		return false
	}
	if isSensitiveKubeconfigKey(nk) {
		return true
	}
	for _, frag := range []string{
		"token", "secret", "password", "passwd", "passphrase",
		"privatekey", "clientkey", "apikey", "accesskey", "secretkey",
		"bearer", "authorization", "cookie", "credential",
	} {
		if strings.Contains(nk, frag) {
			return true
		}
	}
	return false
}

var (
	kubeconfigBearerRe        = regexp.MustCompile(`(?i)\bbearer\s+\S+`)
	kubeconfigCommentSecretRe = regexp.MustCompile(`(?i)\b(?:token|id[-_]?token|refresh[-_]?token|access[-_]?token|password|passwd|passphrase|client[-_]?key(?:[-_]?data)?|client[-_]?certificate[-_]?data|client[-_]?secret|secret[-_]?key|access[-_]?key|api[-_]?key|private[-_]?key|secret|authorization|cookie)\s*[:=]\s*\S+`)
)

func sanitizeKubeconfigComment(c string, extraSecrets ...string) (string, bool) {
	if c == "" {
		return c, false
	}
	orig := c
	if strings.Contains(c, "-----BEGIN") && strings.Contains(c, "PRIVATE KEY") {
		return "# " + kubeconfigRedacted, true
	}
	for _, sec := range extraSecrets {
		if len(sec) >= 6 && strings.Contains(c, sec) {
			c = strings.ReplaceAll(c, sec, kubeconfigRedacted)
		}
	}
	if kubeconfigBearerRe.MatchString(c) {
		c = kubeconfigBearerRe.ReplaceAllString(c, "Bearer "+kubeconfigRedacted)
	}
	if kubeconfigCommentSecretRe.MatchString(c) {
		c = kubeconfigCommentSecretRe.ReplaceAllStringFunc(c, func(m string) string {
			if idx := strings.IndexAny(m, ":="); idx >= 0 {
				return m[:idx+1] + " " + kubeconfigRedacted
			}
			return kubeconfigRedacted
		})
	}
	return c, c != orig
}

func sanitizeYAMLNodeComments(n *yaml.Node, extraSecrets ...string) bool {
	if n == nil {
		return false
	}
	changed := false
	if c, ok := sanitizeKubeconfigComment(n.HeadComment, extraSecrets...); ok {
		n.HeadComment = c
		changed = true
	}
	if c, ok := sanitizeKubeconfigComment(n.LineComment, extraSecrets...); ok {
		n.LineComment = c
		changed = true
	}
	if c, ok := sanitizeKubeconfigComment(n.FootComment, extraSecrets...); ok {
		n.FootComment = c
		changed = true
	}
	return changed
}

func sanitizeYAMLNode(n *yaml.Node, extraSecrets ...string) bool {
	if n == nil {
		return false
	}
	changed := sanitizeYAMLNodeComments(n, extraSecrets...)
	switch n.Kind {
	case yaml.DocumentNode:
		for _, child := range n.Content {
			if sanitizeYAMLNode(child, extraSecrets...) {
				changed = true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			vn := n.Content[i+1]
			if sanitizeYAMLNodeComments(kn, extraSecrets...) {
				changed = true
			}
			nk := normalizeCredKey(kn.Value)
			if isSensitiveKubeconfigKey(kn.Value) {
				if sanitizeYAMLNodeComments(vn, extraSecrets...) {
					changed = true
				}
				if vn.Kind == yaml.ScalarNode {
					if vn.Value != "" && vn.Value != kubeconfigRedacted {
						vn.Value = kubeconfigRedacted
						vn.Tag = "!!str"
						changed = true
					}
				} else if len(vn.Content) > 0 {
					vn.Kind = yaml.ScalarNode
					vn.Tag = "!!str"
					vn.Value = kubeconfigRedacted
					vn.Content = nil
					changed = true
				}
				continue
			}
			if nk == "certificateauthoritydata" {
				if sanitizeYAMLNodeComments(vn, extraSecrets...) {
					changed = true
				}
				if vn.Kind == yaml.ScalarNode {
					if cleaned := sanitizeKubeconfigText(vn.Value, extraSecrets...); cleaned != vn.Value {
						vn.Value = cleaned
						changed = true
					}
				}
				continue
			}
			if nk == "exec" && vn.Kind == yaml.MappingNode {
				if sanitizeExecYAMLNode(vn, extraSecrets...) {
					changed = true
				}
				continue
			}
			if sanitizeYAMLNode(vn, extraSecrets...) {
				changed = true
			}
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if sanitizeYAMLNode(item, extraSecrets...) {
				changed = true
			}
		}
	case yaml.ScalarNode:
		if cleaned := sanitizeKubeconfigText(n.Value, extraSecrets...); cleaned != n.Value {
			n.Value = cleaned
			changed = true
		}
	}
	return changed
}

func sanitizeExecYAMLNode(n *yaml.Node, extraSecrets ...string) bool {
	changed := sanitizeYAMLNodeComments(n, extraSecrets...)
	for i := 0; i+1 < len(n.Content); i += 2 {
		kn := n.Content[i]
		vn := n.Content[i+1]
		if sanitizeYAMLNodeComments(kn, extraSecrets...) {
			changed = true
		}
		switch kn.Value {
		case "args":
			if vn.Kind == yaml.SequenceNode {
				if sanitizeYAMLNodeComments(vn, extraSecrets...) {
					changed = true
				}
				for j := 0; j < len(vn.Content); j++ {
					an := vn.Content[j]
					if sanitizeYAMLNodeComments(an, extraSecrets...) {
						changed = true
					}
					if an.Kind != yaml.ScalarNode || an.Value == "" {
						continue
					}
					s := an.Value
					if strings.HasPrefix(s, "-") {
						if eq := strings.IndexByte(s, '='); eq > 0 {
							flag := strings.TrimLeft(s[:eq], "-")
							if isSensitiveExecKey(flag) && s[eq+1:] != "" {
								if next := s[:eq+1] + kubeconfigRedacted; next != an.Value {
									an.Value = next
									changed = true
								}
								continue
							}
						} else {
							flag := strings.TrimLeft(s, "-")
							if isSensitiveExecKey(flag) && j+1 < len(vn.Content) {
								nextNode := vn.Content[j+1]
								if nextNode.Kind == yaml.ScalarNode && nextNode.Value != "" && nextNode.Value != kubeconfigRedacted {
									nextNode.Value = kubeconfigRedacted
									nextNode.Tag = "!!str"
									changed = true
								}
								j++
								continue
							}
						}
					}
					if cleaned := sanitizeKubeconfigText(s, extraSecrets...); cleaned != s {
						an.Value = cleaned
						changed = true
					}
				}
				continue
			}
		case "env":
			if vn.Kind == yaml.SequenceNode {
				if sanitizeYAMLNodeComments(vn, extraSecrets...) {
					changed = true
				}
				for _, item := range vn.Content {
					if item.Kind != yaml.MappingNode {
						if sanitizeYAMLNode(item, extraSecrets...) {
							changed = true
						}
						continue
					}
					if sanitizeYAMLNodeComments(item, extraSecrets...) {
						changed = true
					}
					var envName string
					var valNode *yaml.Node
					for k := 0; k+1 < len(item.Content); k += 2 {
						switch item.Content[k].Value {
						case "name":
							envName = item.Content[k+1].Value
						case "value":
							valNode = item.Content[k+1]
						}
					}
					if isSensitiveExecKey(envName) && valNode != nil && valNode.Kind == yaml.ScalarNode {
						if valNode.Value != "" && valNode.Value != kubeconfigRedacted {
							valNode.Value = kubeconfigRedacted
							valNode.Tag = "!!str"
							changed = true
						}
						continue
					}
					if sanitizeYAMLNode(item, extraSecrets...) {
						changed = true
					}
				}
				continue
			}
		}
		if isSensitiveKubeconfigKey(kn.Value) {
			if vn.Kind == yaml.ScalarNode && vn.Value != "" && vn.Value != kubeconfigRedacted {
				vn.Value = kubeconfigRedacted
				vn.Tag = "!!str"
				changed = true
			}
			continue
		}
		if sanitizeYAMLNode(vn, extraSecrets...) {
			changed = true
		}
	}
	return changed
}

func sanitizeKubeconfigText(s string, extraSecrets ...string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "-----BEGIN") && strings.Contains(s, "PRIVATE KEY") {
		return kubeconfigRedacted
	}
	for _, sec := range extraSecrets {
		if len(sec) >= 6 && strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, kubeconfigRedacted)
		}
	}
	if kubeconfigBearerRe.MatchString(s) {
		s = kubeconfigBearerRe.ReplaceAllString(s, "Bearer "+kubeconfigRedacted)
	}
	return s
}

func sanitizeExecArgs(args []any, extraSecrets ...string) {
	for i := 0; i < len(args); i++ {
		s, ok := args[i].(string)
		if !ok || s == "" {
			continue
		}
		if strings.HasPrefix(s, "-") {
			if eq := strings.IndexByte(s, '='); eq > 0 {
				flag := strings.TrimLeft(s[:eq], "-")
				if isSensitiveExecKey(flag) && s[eq+1:] != "" {
					args[i] = s[:eq+1] + kubeconfigRedacted
					continue
				}
			} else {
				flag := strings.TrimLeft(s, "-")
				if isSensitiveExecKey(flag) && i+1 < len(args) {
					if next, ok := args[i+1].(string); ok && next != "" {
						args[i+1] = kubeconfigRedacted
					}
					i++
					continue
				}
			}
		}
		args[i] = sanitizeKubeconfigText(s, extraSecrets...)
	}
}

func sanitizeExecEnv(env []any, extraSecrets ...string) {
	for _, item := range env {
		em, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := em["name"].(string)
		if isSensitiveExecKey(name) {
			if val, ok := em["value"].(string); ok && val != "" {
				em["value"] = kubeconfigRedacted
			}
			continue
		}
		sanitizeKubeconfigMap(em, extraSecrets...)
	}
}

func sanitizeKubeconfigValue(v any, extraSecrets ...string) any {
	switch x := v.(type) {
	case map[string]any:
		sanitizeKubeconfigMap(x, extraSecrets...)
		return x
	case map[any]any:
		conv := make(map[string]any, len(x))
		for k, val := range x {
			conv[fmt.Sprint(k)] = val
		}
		sanitizeKubeconfigMap(conv, extraSecrets...)
		return conv
	case []any:
		for i, el := range x {
			x[i] = sanitizeKubeconfigValue(el, extraSecrets...)
		}
		return x
	case string:
		return sanitizeKubeconfigText(x, extraSecrets...)
	default:
		return v
	}
}

func sanitizeKubeconfigMap(m map[string]any, extraSecrets ...string) {
	for k, v := range m {
		nk := normalizeCredKey(k)
		if isSensitiveKubeconfigKey(k) {
			if s, ok := v.(string); ok {
				if s != "" {
					m[k] = kubeconfigRedacted
				}
			} else if v != nil {
				m[k] = kubeconfigRedacted
			}
			continue
		}
		if nk == "certificateauthoritydata" {
			if s, ok := v.(string); ok {
				m[k] = sanitizeKubeconfigText(s, extraSecrets...)
			}
			continue
		}
		if nk == "exec" {
			if em, ok := v.(map[string]any); ok {
				if args, ok := em["args"].([]any); ok {
					sanitizeExecArgs(args, extraSecrets...)
				}
				if env, ok := em["env"].([]any); ok {
					sanitizeExecEnv(env, extraSecrets...)
				}
				for ek, ev := range em {
					if ek == "args" || ek == "env" {
						continue
					}
					if isSensitiveKubeconfigKey(ek) {
						if s, ok := ev.(string); ok && s != "" {
							em[ek] = kubeconfigRedacted
						} else if !ok && ev != nil {
							em[ek] = kubeconfigRedacted
						}
						continue
					}
					em[ek] = sanitizeKubeconfigValue(ev, extraSecrets...)
				}
				continue
			}
		}
		m[k] = sanitizeKubeconfigValue(v, extraSecrets...)
	}
}

// SanitizeKubeconfig redacts embedded credentials (tokens, passwords, private
// keys, client-key-data, OIDC id/refresh tokens, sensitive exec args/env) from
// a YAML kubeconfig while preserving cluster endpoint, CA data, and cloudlogin
// exec-plugin configuration. Invalid or non-mapping input falls back to
// SanitizeCloudBodyWithExtra fail-closed.
func SanitizeKubeconfig(raw string, extraSecrets ...string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(raw), &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return clierrors.SanitizeCloudBodyWithExtra(raw, extraSecrets...)
	}
	if !sanitizeYAMLNode(&doc, extraSecrets...) {
		return raw
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return clierrors.SanitizeCloudBodyWithExtra(raw, extraSecrets...)
	}
	return string(out)
}

func looksLikeKubeconfigYAML(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "client-key-data:") || strings.Contains(lower, "client_key_data:") ||
		strings.Contains(lower, "client-key:") || strings.Contains(lower, "client_key:") {
		return true
	}
	if !strings.Contains(s, "\n") && !strings.Contains(s, "apiVersion:") {
		return false
	}
	hasHeader := strings.Contains(s, "apiVersion:") || strings.Contains(s, "kind: Config") || strings.Contains(s, "kind: \"Config\"")
	hasSection := strings.Contains(lower, "users:") || strings.Contains(lower, "clusters:") || strings.Contains(lower, "contexts:")
	return hasHeader && hasSection
}

func sanitizeKubeconfigFieldString(s string, extraSecrets ...string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s
	}
	if !strings.ContainsAny(trimmed, " \t\r\n:") {
		if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) > 0 {
			decoded := string(b)
			if looksLikeKubeconfigYAML(decoded) || strings.Contains(strings.ToLower(decoded), "token:") || strings.Contains(strings.ToLower(decoded), "password:") || strings.Contains(decoded, "PRIVATE KEY") {
				clean := SanitizeKubeconfig(decoded, extraSecrets...)
				return base64.StdEncoding.EncodeToString([]byte(clean))
			}
		}
	}
	return SanitizeKubeconfig(s, extraSecrets...)
}

func sanitizeClusterValue(v any, extraSecrets ...string) any {
	switch x := v.(type) {
	case map[string]any:
		SanitizeClusterObject(x, extraSecrets...)
		return x
	case []any:
		for i, el := range x {
			x[i] = sanitizeClusterValue(el, extraSecrets...)
		}
		return x
	case string:
		if looksLikeKubeconfigYAML(x) {
			return SanitizeKubeconfig(x, extraSecrets...)
		}
		return sanitizeKubeconfigText(x, extraSecrets...)
	default:
		return v
	}
}

// SanitizeClusterObject redacts embedded kubeconfig credentials and sensitive
// credential fields if the cluster API unexpectedly returns them in a cluster
// description (k8s_get).
func SanitizeClusterObject(m map[string]any, extraSecrets ...string) {
	for k, v := range m {
		nk := normalizeCredKey(k)
		if nk == "kubeconfig" {
			switch x := v.(type) {
			case string:
				m[k] = sanitizeKubeconfigFieldString(x, extraSecrets...)
			case map[string]any:
				sanitizeKubeconfigMap(x, extraSecrets...)
			default:
				m[k] = sanitizeKubeconfigValue(v, extraSecrets...)
			}
			continue
		}
		if isSensitiveKubeconfigKey(k) {
			if s, ok := v.(string); ok {
				if s != "" {
					m[k] = kubeconfigRedacted
				}
			} else if v != nil {
				m[k] = kubeconfigRedacted
			}
			continue
		}
		m[k] = sanitizeClusterValue(v, extraSecrets...)
	}
}
