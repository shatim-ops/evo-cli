// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package dns

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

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
		inertMarker = "INERT-DNS-DUP-MARKER-7722"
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
			forbidSub: []string{inertMarker, "dns API 422: ok"},
		},
		{
			name:      "duplicate_key_marker_second",
			body:      fmt.Sprintf(`{"message":"ok","message":%q}`, inertMarker),
			wantSub:   wantAmbig,
			forbidSub: []string{inertMarker, "dns API 422: ok"},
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

			c := New("dns-test-token-123456", "proj-1", srv.URL)
			_, err := c.ListZones(context.Background(), "public")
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

	t.Run("active_client_token_survives_both_fifo_overflows", func(t *testing.T) {
		const activeTok = "dns-active-client-cred-992233"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `{"message":"denied for %s"}`, activeTok)
		}))
		defer srv.Close()

		c := New(activeTok, "proj-1", srv.URL)
		for i := 0; i < 1200; i++ {
			clierrors.RegisterProcessSecret(fmt.Sprintf("dns-ephemeral-overflow-%05d", i))
		}
		for i := 0; i < 320; i++ {
			clierrors.PinProcessSecret(fmt.Sprintf("dns-pinned-overflow-%05d", i))
		}

		_, err := c.ListZones(context.Background(), "public")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if strings.Contains(err.Error(), activeTok) {
			t.Fatalf("active DNS client token leaked after FIFO overflows: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("expected [REDACTED] in %q", err.Error())
		}
	})
}

func TestAPIErrorReusesSanitizedCause(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	const token = "fixture-dns-active-32091"
	c := &Client{token: token}
	for _, body := range []string{
		`{"message":"safe response"}`,
		`{"detail":"safe response"}`,
		`{"message":"` + token + `"}`,
		`{"detail":"` + token + `"}`,
		`{"message":"` + token + `","message":"safe"}`,
	} {
		err := c.apiError(422, []byte(body))
		var cause *clierrors.CloudError
		if !errors.As(err, &cause) || cause.Status != 422 || cause.Service != "dns" {
			t.Fatal("lost DNS status")
		}
		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			var next *clierrors.CloudError
			if !errors.As(err, &next) || next != cause || strings.Contains(err.Error(), token) || strings.Contains(cause.Body, token) {
				t.Fatal("unexpected cause or reflected credential")
			}
			if !strings.Contains(body, token) && !strings.Contains(err.Error(), "safe response") {
				t.Fatal("lost non-sensitive detail")
			}
			if strings.Contains(err.Error(), "отклонил") != (lang == i18n.RU) {
				t.Fatal("wrong output language")
			}
		}
	}
	const late = "fixture-dns-later-01942"
	err := c.apiError(422, []byte(late))
	clierrors.RegisterProcessSecret(late)
	if strings.Contains(err.Error(), late) {
		t.Fatal("newly registered secret was not masked at output")
	}
}
