// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestK8sKubeconfigAndGet_SanitizesEmbeddedCredentials(t *testing.T) {
	const (
		clusterID     = "00000000-0000-4000-8000-00000000c801"
		tokCanary     = "CANARY-MK8S-YAML-TOKEN-801"
		passCanary    = "CANARY-MK8S-YAML-PASS-802"
		keyCanary     = "Q0FOQVJZLU1LOFMtS0VZLTgwMw=="
		idTokCanary   = "CANARY-MK8S-ID-TOKEN-804"
		refTokCanary  = "CANARY-MK8S-REFRESH-TOKEN-805"
		mintedToken   = "MINTED-EMBEDDED-BEARER-TOKEN-806"
		caData        = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t"
		apiServerAddr = "https://203.0.113.88:6443"
	)

	kcYAML := `apiVersion: v1
kind: Config
clusters:
- name: demo
  cluster:
    server: ` + apiServerAddr + `
    certificate-authority-data: ` + caData + `
contexts:
- name: demo
  context:
    cluster: demo
    user: demo
current-context: demo
users:
- name: demo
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
`
	kcB64 := base64.StdEncoding.EncodeToString([]byte(kcYAML))

	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case req.URL.Host == "id.cloud.ru":
			body = `{"id_token":"` + mintedToken + `"}`
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, ":getKubeConfig"):
			body = `{"config":"` + kcB64 + `"}`
		case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters/"+clusterID:
			b, err := json.Marshal(map[string]any{
				"id":         clusterID,
				"name":       "demo-cluster",
				"status":     "RUNNING",
				"kubeconfig": kcYAML,
			})
			if err != nil {
				return nil, err
			}
			body = string(b)
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	secrets := []string{tokCanary, passCanary, keyCanary, idTokCanary, refTokCanary}

	for _, readOnly := range []bool{false, true} {
		mode := "normal"
		if readOnly {
			mode = "read_only"
		}
		t.Run(mode, func(t *testing.T) {
			r, _ := faultToolsRegistry(t, &faultCloud{})
			if readOnly {
				r.SetReadOnly()
			}

			// 1. k8s_kubeconfig(embed_token=false): must redact embedded secrets and preserve server/CA/cloudlogin.
			out, isErr := r.handlers["k8s_kubeconfig"](context.Background(), map[string]any{
				"cluster_id":  clusterID,
				"embed_token": false,
			})
			if isErr {
				t.Fatalf("k8s_kubeconfig(embed_token=false) failed: %s", out)
			}
			for _, sec := range secrets {
				if strings.Contains(out, sec) {
					t.Errorf("k8s_kubeconfig(embed_token=false) leaked secret %q:\n%s", sec, out)
				}
			}
			for _, keep := range []string{apiServerAddr, caData, "cloudlogin", "[REDACTED]"} {
				if !strings.Contains(out, keep) {
					t.Errorf("k8s_kubeconfig(embed_token=false) missing %q:\n%s", keep, out)
				}
			}

			// 2. k8s_get with unexpected kubeconfig field: must redact embedded secrets in both normal and --read-only.
			getOut, getErr := r.handlers["k8s_get"](context.Background(), map[string]any{
				"cluster_id": clusterID,
			})
			if getErr {
				t.Fatalf("k8s_get failed: %s", getOut)
			}
			for _, sec := range secrets {
				if strings.Contains(getOut, sec) {
					t.Errorf("k8s_get leaked secret %q:\n%s", sec, getOut)
				}
			}
			if !strings.Contains(getOut, "demo-cluster") || !strings.Contains(getOut, "[REDACTED]") {
				t.Errorf("k8s_get missing expected cluster fields or redaction:\n%s", getOut)
			}

			// 3. Normal mode only: k8s_kubeconfig(embed_token=true) still embeds the minted OIDC token
			// and does not leak stale embedded credentials from the upstream kubeconfig.
			if !readOnly {
				embOut, embErr := r.handlers["k8s_kubeconfig"](context.Background(), map[string]any{
					"cluster_id":  clusterID,
					"embed_token": true, "confirmed": true,
				})
				if embErr {
					t.Fatalf("k8s_kubeconfig(embed_token=true) failed: %s", embOut)
				}
				if !strings.Contains(embOut, mintedToken) {
					t.Errorf("k8s_kubeconfig(embed_token=true) missing minted token:\n%s", embOut)
				}
				for _, sec := range secrets {
					if strings.Contains(embOut, sec) {
						t.Errorf("k8s_kubeconfig(embed_token=true) leaked upstream secret %q:\n%s", sec, embOut)
					}
				}
			}
		})
	}
}

func TestK8sGet_SanitizesClientKeyPlainAndBase64(t *testing.T) {
	const (
		clusterID     = "00000000-0000-4000-8000-00000000c802"
		plainCanary   = "CANARY-CLIENT-KEY-PLAIN-811"
		b64RawCanary  = "CANARY-CLIENT-KEY-B64-812"
		dashedCanary  = "CANARY-CLIENT-KEY-DASHED-813"
		camelCanary   = "CANARY-CLIENT-KEY-CAMEL-814"
		caData        = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0t"
		apiServerAddr = "https://203.0.113.89:6443"
	)
	b64Canary := base64.StdEncoding.EncodeToString([]byte(b64RawCanary))
	camelB64 := base64.StdEncoding.EncodeToString([]byte(camelCanary))

	kcYAML := `apiVersion: v1
kind: Config
clusters:
- name: demo
  cluster:
    server: ` + apiServerAddr + `
    certificate-authority-data: ` + caData + `
contexts:
- name: demo
  context:
    cluster: demo
    user: demo
current-context: demo
users:
- name: demo
  user:
    client_key: ` + plainCanary + `
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: cloudlogin
      args:
      - get-token
      - --iam-url=https://id.cloud.ru/auth/system/openid/token
`

	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/v3/clusters/"+clusterID {
			b, err := json.Marshal(map[string]any{
				"id":         clusterID,
				"name":       "demo-cluster",
				"status":     "RUNNING",
				"client_key": plainCanary,
				"client-key": dashedCanary,
				"clientKey":  camelB64,
				"nested": map[string]any{
					"client_key": b64Canary,
					"clientKey":  camelCanary,
				},
				"kubeconfig": kcYAML,
			})
			if err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(b))),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	leaks := []string{plainCanary, b64RawCanary, b64Canary, dashedCanary, camelCanary, camelB64}

	for _, readOnly := range []bool{false, true} {
		mode := "normal"
		if readOnly {
			mode = "read_only"
		}
		t.Run(mode, func(t *testing.T) {
			r, _ := faultToolsRegistry(t, &faultCloud{})
			if readOnly {
				r.SetReadOnly()
			}
			out, isErr := r.handlers["k8s_get"](context.Background(), map[string]any{
				"cluster_id": clusterID,
			})
			if isErr {
				t.Fatalf("k8s_get failed: %s", out)
			}
			for _, sec := range leaks {
				if strings.Contains(out, sec) {
					t.Errorf("k8s_get(%s) leaked secret %q:\n%s", mode, sec, out)
				}
			}
			for _, keep := range []string{"demo-cluster", apiServerAddr, caData, "cloudlogin", "[REDACTED]"} {
				if !strings.Contains(out, keep) {
					t.Errorf("k8s_get(%s) missing expected field %q:\n%s", mode, keep, out)
				}
			}
		})
	}
}
