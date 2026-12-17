// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const sampleKC = `apiVersion: v1
kind: Config
clusters:
- name: pg-mon
  cluster:
    server: https://203.0.113.50:6443
    certificate-authority-data: LS0tLS1CRUdJTg==
contexts:
- name: pg-mon
  context: {cluster: pg-mon, user: pg-mon}
current-context: pg-mon
users:
- name: pg-mon
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      args:
      - get-token
      - --iam-url=https://id.cloud.ru/auth/system/openid/token
      command: cloudlogin
      interactiveMode: Never
`

func TestOIDCURLFromKubeconfig(t *testing.T) {
	got := OIDCURLFromKubeconfig(sampleKC)
	want := "https://id.cloud.ru/auth/system/openid/token"
	if got != want {
		t.Fatalf("iam-url: got %q want %q", got, want)
	}
}

func TestEmbedToken(t *testing.T) {
	out, err := EmbedToken(sampleKC, "TESTTOKEN123")
	if err != nil {
		t.Fatal(err)
	}
	// exec plugin must be gone; token must be present; server/CA preserved.
	for _, must := range []string{"token: TESTTOKEN123", "server: https://203.0.113.50:6443", "certificate-authority-data"} {
		if !contains(out, must) {
			t.Errorf("embedded kubeconfig missing %q\n---\n%s", must, out)
		}
	}
	for _, forbidden := range []string{"cloudlogin", "exec:"} {
		if contains(out, forbidden) {
			t.Errorf("embedded kubeconfig still has %q\n---\n%s", forbidden, out)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestSanitizeKubeconfig_RedactsEmbeddedCredentialsPreservesExecPlugin(t *testing.T) {
	const (
		tokCanary      = "CANARY-EMBEDDED-TOKEN-991"
		passCanary     = "CANARY-PASSWORD-992"
		keyCanary      = "Q0FOQVJZLVBSSVZBVEUtS0VZLTk5Mw=="
		idTokCanary    = "CANARY-ID-TOKEN-994"
		refTokCanary   = "CANARY-REFRESH-TOKEN-995"
		execEnvCanary  = "CANARY-EXEC-ENV-SECRET-996"
		execArgCanary  = "CANARY-EXEC-ARG-TOKEN-997"
		execArg2Canary = "CANARY-EXEC-ARG-PASS-998"
		commentCanary  = "CANARY-COMMENT-SECRET-999"
	)

	raw := `apiVersion: v1
kind: Config
# token: ` + commentCanary + `
clusters:
- name: prod
  cluster:
    server: https://203.0.113.50:6443
    certificate-authority-data: LS0tLS1CRUdJTg==
contexts:
- name: prod
  context:
    cluster: prod
    user: prod
current-context: prod
users:
- name: prod
  user:
    token: ` + tokCanary + `
    password: ` + passCanary + `
    client-key-data: ` + keyCanary + `
    auth-provider:
      name: oidc
      config:
        id-token: ` + idTokCanary + `
        refresh-token: ` + refTokCanary + `
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: cloudlogin
      args:
      - get-token
      - --iam-url=https://id.cloud.ru/auth/system/openid/token
      - --token=` + execArgCanary + `
      - --password
      - ` + execArg2Canary + `
      env:
      - name: OIDC_SECRET_TOKEN
        value: ` + execEnvCanary + `
      - name: LOG_LEVEL
        value: info
`

	got := SanitizeKubeconfig(raw)
	for _, secret := range []string{
		tokCanary, passCanary, keyCanary, idTokCanary, refTokCanary,
		execEnvCanary, execArgCanary, execArg2Canary, commentCanary,
	} {
		if strings.Contains(got, secret) {
			t.Errorf("SanitizeKubeconfig leaked %q:\n%s", secret, got)
		}
	}
	for _, keep := range []string{
		"server: https://203.0.113.50:6443",
		"certificate-authority-data: LS0tLS1CRUdJTg==",
		"command: cloudlogin",
		"--iam-url=https://id.cloud.ru/auth/system/openid/token",
		"value: info",
		"[REDACTED]",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("SanitizeKubeconfig dropped %q:\n%s", keep, got)
		}
	}
}

func TestGetCluster_SanitizesUnexpectedKubeconfigField(t *testing.T) {
	const (
		tokCanary  = "CANARY-GETCLUSTER-TOKEN-701"
		keyCanary  = "CANARY-GETCLUSTER-KEY-702"
		passCanary = "CANARY-GETCLUSTER-PASS-703"
		b64Tok     = "CANARY-GETCLUSTER-B64TOK-704"
	)

	kcYAML := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://192.0.2.10:6443\nusers:\n- name: u\n  user:\n    token: " + tokCanary + "\n    client-key-data: " + keyCanary + "\n    password: " + passCanary + "\n"
	kcB64YAML := "apiVersion: v1\nkind: Config\nusers:\n- name: u\n  user:\n    token: " + b64Tok + "\n"
	kcB64 := base64.StdEncoding.EncodeToString([]byte(kcB64YAML))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            "cl-1",
			"name":          "demo-cluster",
			"status":        "RUNNING",
			"kubeconfig":    kcYAML,
			"nested":        map[string]any{"kubeConfig": kcB64},
			"inlineConfig":  kcYAML,
			"refresh_token": passCanary,
		})
	}))
	defer srv.Close()

	cli := New("bearer-test-token", "proj-1", srv.URL)
	got, err := cli.GetCluster(context.Background(), "cl-1")
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawJSON)
	for _, secret := range []string{tokCanary, keyCanary, passCanary, b64Tok} {
		if strings.Contains(text, secret) {
			t.Errorf("GetCluster leaked secret %q in response: %s", secret, text)
		}
	}
	if nested, ok := got["nested"].(map[string]any); ok {
		if enc, ok := nested["kubeConfig"].(string); ok {
			if decoded, derr := base64.StdEncoding.DecodeString(enc); derr == nil && strings.Contains(string(decoded), b64Tok) {
				t.Errorf("GetCluster leaked base64 secret %q after decode: %s", b64Tok, string(decoded))
			}
		}
	}
	if got["name"] != "demo-cluster" || got["status"] != "RUNNING" {
		t.Errorf("GetCluster dropped cluster fields: %v", got)
	}
}

func TestSanitizeClusterObject_RedactsClientKeyVariants(t *testing.T) {
	const (
		plainMarker      = "SYNTHETIC-CLIENT-KEY-PLAIN-711"
		dashedMarker     = "SYNTHETIC-CLIENT-KEY-DASHED-712"
		camelMarker      = "SYNTHETIC-CLIENT-KEY-CAMEL-713"
		upperMarker      = "SYNTHETIC-CLIENT-KEY-UPPER-714"
		yamlKeyMarker    = "SYNTHETIC-KUBECONFIG-CLIENT-KEY-715"
		commentKeyMarker = "SYNTHETIC-COMMENT-CLIENT-KEY-716"
		caData           = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t"
		apiServerAddr    = "https://198.51.100.44:6443"
	)
	b64PlainMarker := base64.StdEncoding.EncodeToString([]byte(plainMarker))
	b64DashedMarker := base64.StdEncoding.EncodeToString([]byte(dashedMarker))
	b64CamelMarker := base64.StdEncoding.EncodeToString([]byte(camelMarker))

	kcYAML := "apiVersion: v1\nkind: Config\n# client_key: " + commentKeyMarker + "\nclusters:\n- name: c\n  cluster:\n    server: " + apiServerAddr + "\n    certificate-authority-data: " + caData + "\nusers:\n- name: u\n  user:\n    client_key: " + yamlKeyMarker + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "cl-2",
			"name":       "demo-cluster",
			"status":     "RUNNING",
			"client_key": plainMarker,
			"client-key": b64DashedMarker,
			"clientKey":  camelMarker,
			"CLIENT_KEY": upperMarker,
			"nested": map[string]any{
				"client_key": b64PlainMarker,
				"clientKey":  b64CamelMarker,
			},
			"kubeconfig": kcYAML,
		})
	}))
	defer srv.Close()

	cli := New("bearer-test-token", "proj-1", srv.URL)
	got, err := cli.GetCluster(context.Background(), "cl-2")
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawJSON)
	for _, secret := range []string{
		plainMarker, dashedMarker, camelMarker, upperMarker,
		b64PlainMarker, b64DashedMarker, b64CamelMarker,
		yamlKeyMarker, commentKeyMarker,
	} {
		if strings.Contains(text, secret) {
			t.Errorf("GetCluster leaked client_key secret %q in response: %s", secret, text)
		}
	}
	for _, field := range []string{"client_key", "client-key", "clientKey", "CLIENT_KEY"} {
		if got[field] != kubeconfigRedacted {
			t.Errorf("got[%q] = %v, want %q", field, got[field], kubeconfigRedacted)
		}
	}
	nested, _ := got["nested"].(map[string]any)
	for _, field := range []string{"client_key", "clientKey"} {
		if nested[field] != kubeconfigRedacted {
			t.Errorf("nested[%q] = %v, want %q", field, nested[field], kubeconfigRedacted)
		}
	}
	for _, keep := range []string{"demo-cluster", "RUNNING", apiServerAddr, caData} {
		if !strings.Contains(text, keep) {
			t.Errorf("GetCluster dropped expected field %q: %s", keep, text)
		}
	}
}
