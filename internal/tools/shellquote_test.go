// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func TestShellQuoteCLI(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"cl-1", "'cl-1'"},
		{"$(id)", "'$(id)'"},
		{"`id`", "'`id`'"},
		{"a'$(id)", `'a'\''$(id)'`},
		{"cl-1\nrm -rf /", `'cl-1\nrm -rf /'`},
		{"cl-1\x1b[31m", `'cl-1\x1b[31m'`},
	}
	for _, tc := range cases {
		if got := shellQuoteCLI(tc.in); got != tc.want {
			t.Errorf("shellQuoteCLI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestProvision_RU_CLIHintsSingleQuoteShellMetacharacters(t *testing.T) {
	const hostileID = "$(id)"
	const singleQuoted = "'$(id)'"
	const doubleQuoted = `"$(id)"`

	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })

	t.Run("timeout", func(t *testing.T) {
		cloud := &progressCloud{states: []string{"creating"}, id: hostileID}
		text, isErr, _, _ := provisionRun(t, context.Background(), cloud, false, output.ModeText, 15*time.Millisecond,
			map[string]any{"name": "web", "confirmed": true})
		if !isErr {
			t.Fatalf("expected timeout error, got: %s", text)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, text)
		}
		msg, _ := m["error"].(string)
		if !strings.Contains(msg, "ВМ "+doubleQuoted) {
			t.Errorf("prose VM id should remain quoteCloud: %q", msg)
		}
		if !strings.Contains(msg, "evo vm delete "+singleQuoted) || strings.Contains(msg, "evo vm delete "+doubleQuoted) {
			t.Errorf("CLI command should single-quote hostile id: %q", msg)
		}
	})

	t.Run("failed_state", func(t *testing.T) {
		cloud := &progressCloud{states: []string{"error"}, id: hostileID}
		text, isErr, _, _ := provisionRun(t, context.Background(), cloud, false, output.ModeText, time.Second,
			map[string]any{"name": "web", "confirmed": true})
		if !isErr {
			t.Fatalf("expected failed-state error, got: %s", text)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, text)
		}
		msg, _ := m["error"].(string)
		if !strings.Contains(msg, "ВМ "+doubleQuoted) {
			t.Errorf("prose VM id should remain quoteCloud: %q", msg)
		}
		if !strings.Contains(msg, "evo vm delete "+singleQuoted) || strings.Contains(msg, "evo vm delete "+doubleQuoted) {
			t.Errorf("CLI command should single-quote hostile id: %q", msg)
		}
	})
}

type k8sHostileIDAPI struct{ raAPI }

func (f *k8sHostileIDAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Path == "/v3/clusters" {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rec, `{"id":"op-1","resourceId":"$(id)","done":false}`)
		return rec.Result(), nil
	}
	return f.raAPI.RoundTrip(r)
}

func TestK8sCreate_RU_NoteSingleQuotesShellMetacharacters(t *testing.T) {
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })

	f := &k8sHostileIDAPI{}
	r := raRegistry(t, f, raCloud{subnets: raSubnets()}, nil)
	m, text, isErr := callNamed(t, r, "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "sa-1", "confirmed": true})
	if isErr {
		t.Fatalf("k8s_create failed: %s", text)
	}
	note, _ := m["note"].(string)
	for _, want := range []string{"evo k8s get '$(id)'", "evo k8s kubeconfig '$(id)'"} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want %q", note, want)
		}
	}
	for _, bad := range []string{`evo k8s get "$(id)"`, `evo k8s kubeconfig "$(id)"`} {
		if strings.Contains(note, bad) {
			t.Errorf("note = %q, must not contain %q", note, bad)
		}
	}
}
