// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/postgresql"
)

// D84 (agent run of 1.7.0, №11; owner's decision 05.11): pg_user_create
// asked, and after yes Managed PostgreSQL answered 400 «validate password:
// at least one special character … is required» — API_ERROR, code 5. The
// rule evo observed (2 of 2) is checked before the preview and the
// question: USAGE, code 1, the rule and its source named, the password
// itself in no answer («Риск», R-9, У-4). Nothing is sent.
func TestPgUserCreate_PasswordWithoutSpecialCharRefusedBeforeTheQuestion(t *testing.T) {
	const cluster = "00000000-0000-4000-8000-0000000000e1"
	const password = "Qwerty123456"
	for _, confirmed := range []bool{false, true} {
		f := &fakeDbaas{}
		r := dbaasRegistry(t, f, "")
		m, text, isErr := callNamed(t, r, "pg_user_create", map[string]any{"cluster_id": cluster, "name": "app", "password": password, "confirmed": confirmed})
		if !isErr || m["reason"] != clerrors.CodeUsage || m["status"] == "confirmation_required" {
			t.Errorf("confirmed=%v: want USAGE before the question: %s", confirmed, text)
		}
		if strings.Contains(text, password) {
			t.Errorf("confirmed=%v: the refusal holds the password: %s", confirmed, text)
		}
		if !strings.Contains(text, "special character") {
			t.Errorf("confirmed=%v: the refusal does not name the rule: %s", confirmed, text)
		}
		if len(f.reqs) != 0 {
			t.Errorf("confirmed=%v: sent %v", confirmed, f.reqs)
		}
	}
	// A password with one of the characters goes to the preview, as before.
	r := dbaasRegistry(t, &fakeDbaas{}, "")
	if m, text, _ := callNamed(t, r, "pg_user_create", map[string]any{"cluster_id": cluster, "name": "app", "password": "Qwerty123456!"}); m["status"] != "confirmation_required" {
		t.Errorf("a password by the rule: %s", text)
	}
}

func TestPgUserCreate_InvalidPasswordEncoding(t *testing.T) {
	const canary = "Synthetic!PgCanary84"
	for _, suffix := range []string{"\xff", "\x00"} {
		for _, confirmed := range []bool{false, true} {
			f := &fakeDbaas{}
			r := dbaasRegistry(t, f, "")
			m, text, isErr := callNamed(t, r, "pg_user_create", map[string]any{
				"cluster_id": "00000000-0000-4000-8000-0000000000e1", "name": "app",
				"password": canary + suffix, "confirmed": confirmed,
			})
			if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "UTF-8") || len(f.reqs) != 0 {
				t.Errorf("confirmed=%v: want USAGE before consent and network", confirmed)
			}
			if strings.Contains(text, canary) || strings.Contains(text, suffix) {
				t.Fatal("password data in error")
			}
		}
	}
}

// Check the client before secretWriteAnswer can hide a regression.
func TestPgUserCreate_BadRequestDropsBody(t *testing.T) {
	const password = "Synthetic!PgCanary84"
	base := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = base })
	httpretry.DefaultBase = &pgUsersWorld{status: http.StatusBadRequest, body: `{"message":"not found ` + password + `"}`}
	client := postgresql.New("token", "project", "")
	_, err := client.CreateUser(t.Context(), "cluster", map[string]any{"name": "app", "password": password})
	var refusal *clerrors.CloudError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusBadRequest || refusal.Body != "" || strings.Contains(err.Error(), password) {
		t.Fatal("expected a status-only HTTP 400 error")
	}
}

func TestPgUserCreate_BadRequestHint(t *testing.T) {
	const (
		cluster  = "00000000-0000-4000-8000-0000000000e1"
		password = "Synthetic!PgCanary84"
		echo     = "opaqueRefusal84"
		body     = `{"message":"` + echo + " " + password + `"}`
		want     = "Do not repeat the same call unchanged. Check the username and make sure the cluster is READY. Verify that the password is encoded in UTF-8 and meets the platform requirements."
	)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		made   string
	}{
		{"echo", 400, body, ""},
		{"missing", 400, `{"message":"not found ` + echo + " " + password + `"}`, ""},
		{"quota", 400, `{"code":"quota_exceeded","detail":"` + echo + " " + password + `"}`, ""},
		{"plain", 400, "already exists " + echo + " " + password, ""},
		{"empty", 400, "", ""},
		{"confirmed by list", 400, body, `{"name":"app"}`},
		{"forbidden", 403, body, ""},
		{"internal", 500, body, ""},
		{"unavailable", 503, body, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := dbaasRegistry(t, &fakeDbaas{}, "")
			w := &pgUsersWorld{status: tc.status, body: tc.body, made: tc.made}
			httpretry.DefaultBase = w
			m, text, isErr := callNamed(t, r, "pg_user_create", map[string]any{
				"cluster_id": cluster, "name": "app", "password": password, "confirmed": true,
			})
			if !isErr || w.posts != 1 || m["reason"] != clerrors.CodeAPIError {
				t.Errorf("want one refused create, got posts=%d, isErr=%v, reason=%v", w.posts, isErr, m["reason"])
			}
			if strings.Contains(text, password) || strings.Contains(text, echo) {
				t.Fatal("refusal exposed password or response body")
			}
			hint, _ := m["hint"].(string)
			switch {
			case tc.made != "":
				if hint != pgUser.existsHint(quoteCloud("app")) {
					t.Errorf("expected the existing user hint, got %q", hint)
				}
			case tc.status == http.StatusBadRequest:
				if hint != want || m["details"] != nil {
					t.Errorf("expected only the static 400 hint, got %q, details=%v", hint, m["details"])
				}
			case strings.Contains(hint, "UTF-8"):
				t.Errorf("unexpected 400 hint for HTTP %d", tc.status)
			}
		})
	}
}
