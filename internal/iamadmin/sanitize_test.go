// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package iamadmin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type staticSecretTokenProvider struct {
	tok     string
	secrets []string
}

func (p staticSecretTokenProvider) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: p.tok}, nil
}

func (p staticSecretTokenProvider) ActiveSecrets() []string { return p.secrets }

func TestClient_AmbiguousJSONAndActiveTokenSurvival(t *testing.T) {
	// Overflow in a child so later tests never inherit the full secret tables.
	const child = "EVO_TEST_SECRET_CHILD"
	if os.Getenv(child) != t.Name() {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"="+t.Name())
		if testing.Verbose() {
			cmd.Args = append(cmd.Args, "-test.v")
		}
		output, err := cmd.CombinedOutput()
		out := string(output)
		if err != nil || strings.Contains(out, "no tests to run") || !strings.Contains(out, "PASS") {
			t.Fatalf("isolated %s failed (%v):\n%s", t.Name(), err, out)
		}
		if testing.Verbose() {
			t.Log(out)
		}
		return
	}

	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })
	i18n.SetLang(i18n.EN)

	const (
		inertMarker = "INERT-IAM-DUP-MARKER-7733"
		wantAmbig   = "[response body omitted: ambiguous JSON]"
	)

	cases := []struct {
		name      string
		body      string
		wantSub   string
		forbidSub []string
	}{
		{
			name:      "duplicate_key_marker_first",
			body:      fmt.Sprintf(`{"message":%q,"message":"ok"}`, inertMarker),
			wantSub:   wantAmbig,
			forbidSub: []string{inertMarker, "iam API 422: ok"},
		},
		{
			name:      "duplicate_key_marker_second",
			body:      fmt.Sprintf(`{"message":"ok","message":%q}`, inertMarker),
			wantSub:   wantAmbig,
			forbidSub: []string{inertMarker, "iam API 422: ok"},
		},
		{
			name:      "unambiguous_control",
			body:      `{"message":"subnet not found"}`,
			wantSub:   "subnet not found",
			forbidSub: []string{wantAmbig},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := New(staticSecretTokenProvider{tok: "iam-test-token-123456"}, srv.URL)
			_, err := c.Permissions(context.Background(), "proj-1", "")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			got := err.Error()
			if !strings.Contains(got, "422") {
				t.Errorf("lost HTTP status 422 in %q", got)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("got %q, want substring %q", got, tc.wantSub)
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Errorf("got %q, must not contain %q", got, bad)
				}
			}
		})
	}

	t.Run("active_client_token_and_secret_survive_both_fifo_overflows", func(t *testing.T) {
		const (
			activeTok    = "iam-active-client-token-993344"
			activeSecret = "iam-active-provider-secret-556677"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprintf(w, `{"message":"echo %s and %s"}`, activeTok, activeSecret)
		}))
		defer srv.Close()

		c := New(staticSecretTokenProvider{tok: activeTok, secrets: []string{activeSecret}}, srv.URL)
		for i := 0; i < 1200; i++ {
			clierrors.RegisterProcessSecret(fmt.Sprintf("iam-ephemeral-overflow-%05d", i))
		}
		for i := 0; i < 320; i++ {
			clierrors.PinProcessSecret(fmt.Sprintf("iam-pinned-overflow-%05d", i))
		}

		_, err := c.Permissions(context.Background(), "proj-1", "")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), activeTok) || strings.Contains(err.Error(), activeSecret) {
			t.Fatalf("active IAM credentials leaked after FIFO overflows: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected [REDACTED] in %q", err.Error())
		}
	})
}
