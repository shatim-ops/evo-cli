// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
