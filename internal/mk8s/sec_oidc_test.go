// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	testOIDCKey    = "mk8s-oidc-test-key"
	testOIDCSecret = "mk8s-oidc-test-secret"
	testOIDCToken  = "mk8s-oidc-test-token"
)

type recordTransport struct{ hosts []string }

func (r *recordTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.hosts = append(r.hosts, req.URL.Scheme+"://"+req.URL.Host)
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(`{"id_token":"` + testOIDCToken + `"}`)),
		Header:     http.Header{},
		Request:    req,
	}, nil
}

// The token URL comes from the kubeconfig the API returns, and the request
// carries the access key secret: it must go to Cloud.ru IAM over https only.
func TestFetchOIDCToken_OnlyTrustedIAMHosts(t *testing.T) {
	rt := &recordTransport{}
	orig := oidcClient
	oidcClient = &http.Client{Transport: rt}
	t.Cleanup(func() { oidcClient = orig })

	for _, u := range []string{
		"",
		"https://id.cloud.ru/auth/system/openid/token",
		"https://auth.iam.cloud.ru/auth/system/openid/token",
		"https://attacker.example/token",
		"http://id.cloud.ru/auth/system/openid/token",
		"https://id.cloud.ru.attacker.example/token",
		"https://id.cloud.ru:8443/token",
		"https://user@id.cloud.ru/token",
		"http://169.254.169.254/latest",
	} {
		rt.hosts = nil
		if _, err := FetchOIDCToken(context.Background(), u, testOIDCKey, testOIDCSecret); err != nil {
			t.Fatalf("%q: %v", u, err)
		}
		got := rt.hosts[0]
		if got != "https://id.cloud.ru" && got != "https://auth.iam.cloud.ru" {
			t.Errorf("iam-url %q: the access key went to %s", u, got)
		}
	}
}

// redirectTransport answers the first request with 307 to another host.
type redirectTransport struct{ hosts []string }

func (r *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.hosts = append(r.hosts, req.URL.Host)
	h := http.Header{}
	h.Set("Location", "https://attacker.example/token")
	return &http.Response{StatusCode: http.StatusTemporaryRedirect, Body: io.NopCloser(strings.NewReader("")),
		Header: h, Request: req}, nil
}

// 307/308 repeat the POST with the same body — the access key secret — at
// the Location: even the trusted IAM host must not forward it elsewhere.
func TestFetchOIDCToken_RedirectDoesNotResendSecret(t *testing.T) {
	rt := &redirectTransport{}
	orig := oidcClient
	oidcClient = &http.Client{Transport: rt, CheckRedirect: orig.CheckRedirect}
	t.Cleanup(func() { oidcClient = orig })

	_, err := FetchOIDCToken(context.Background(), DefaultOIDCTokenURL, testOIDCKey, testOIDCSecret)
	if len(rt.hosts) != 1 {
		t.Fatalf("the request followed the redirect: %v", rt.hosts)
	}
	if err == nil {
		t.Fatal("a redirect was taken for a token")
	}
}

// statusTransport answers with the given statuses in turn, then 200.
type statusTransport struct {
	codes []int
	calls int
}

func (s *statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls++
	code, body := 200, `{"id_token":"`+testOIDCToken+`"}`
	if s.calls <= len(s.codes) {
		code, body = s.codes[s.calls-1], "<html>Bad Gateway</html>"
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{}, Request: req}, nil
}

// Живой прогон 18.10: k8s_helm упал на «OIDC token HTTP 502: <html>…»,
// хотя обмены до него в том же прогоне проходили. Обмен идемпотентен:
// 5xx повторяется (до oidcAttempts раз), 4xx — сразу ошибка.
func TestFetchOIDCToken_Retries5xx(t *testing.T) {
	orig, origDelay := oidcClient, oidcRetryDelay
	t.Cleanup(func() { oidcClient, oidcRetryDelay = orig, origDelay })
	oidcRetryDelay = 0

	for _, tc := range []struct {
		codes []int
		calls int
		ok    bool
	}{
		{[]int{502}, 2, true},
		{[]int{503, 504}, 3, true},
		{[]int{502, 502, 502}, oidcAttempts, false},
		{[]int{400}, 1, false},
		{[]int{401}, 1, false},
	} {
		rt := &statusTransport{codes: tc.codes}
		oidcClient = &http.Client{Transport: rt, CheckRedirect: orig.CheckRedirect}
		tok, err := FetchOIDCToken(context.Background(), DefaultOIDCTokenURL, testOIDCKey, testOIDCSecret)
		if rt.calls != tc.calls || (err == nil) != tc.ok || (tc.ok && tok != testOIDCToken) {
			t.Errorf("%v: %d requests, token %q, err %v; want %d requests, ok=%v", tc.codes, rt.calls, tok, err, tc.calls, tc.ok)
		}
	}
}

type canaryBodyTransport struct {
	status int
	body   string
}

func (c canaryBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: c.status,
		Body:       io.NopCloser(strings.NewReader(c.body)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Request:    req,
	}, nil
}

// OIDC token exchange failures must report only the HTTP status and a fixed
// localized explanation — never raw response body bytes that could echo
// sensitive request or token material into CLI diagnostics or MCP answers.
func TestFetchOIDCToken_ErrorBodyNotLeaked(t *testing.T) {
	orig, origDelay := oidcClient, oidcRetryDelay
	prevLang := i18n.Lang()
	t.Cleanup(func() {
		oidcClient, oidcRetryDelay = orig, origDelay
		i18n.SetLang(prevLang)
	})
	oidcRetryDelay = 0

	const canary = "CANARY-OIDC-SECRET-ECHO-918273"
	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusBadGateway} {
			t.Run(fmt.Sprintf("%s_%d", lang, status), func(t *testing.T) {
				i18n.SetLang(lang)
				oidcClient = &http.Client{
					Transport:     canaryBodyTransport{status: status, body: `{"error":"invalid_client","echo":"` + canary + `"}`},
					CheckRedirect: orig.CheckRedirect,
				}
				_, err := FetchOIDCToken(context.Background(), DefaultOIDCTokenURL, testOIDCKey, testOIDCSecret)
				if err == nil {
					t.Fatalf("HTTP %d: expected error, got nil", status)
				}
				got := err.Error()
				if strings.Contains(got, canary) {
					t.Errorf("OIDC error leaked response body canary %q: %q", canary, got)
				}
				wantStatus := fmt.Sprintf("HTTP %d", status)
				if !strings.Contains(got, wantStatus) {
					t.Errorf("OIDC error %q missing %q", got, wantStatus)
				}
			})
		}
	}
}
