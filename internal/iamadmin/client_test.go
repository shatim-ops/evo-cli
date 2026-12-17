// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package iamadmin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// The world of the Administration API, from its public specification
// (iam-gw-public.yaml): the spec's camelCase, or — snake — the live API's
// snake_case (IAM-2). No network.
const (
	project = "00000000-0000-4000-8000-0000000000a1"
	saID    = "00000000-0000-4000-8000-0000000000c1"
	token   = "TOKEN-VALUE-MUST-NOT-LEAVE"
	secret  = "SECRET-VALUE-MUST-NOT-LEAVE"
)

type world struct {
	snake  bool
	status int // answer to every request instead of the list
	pages  int // pages of the list (default 1)
	mu     sync.Mutex
	asked  []*http.Request
}

type staticToken struct{}

func (staticToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: token, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (w *world) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(srv.Close)
	c := New(staticToken{}, srv.URL)
	// The retries of httpretry, without its production waits.
	c.http.Transport.(*httpretry.Transport).Backoff = time.Millisecond
	return c
}

// key turns a camelCase key of the spec into the live API's snake_case.
func (w *world) key(k string) string {
	if !w.snake {
		return k
	}
	return snake(k)
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	w.asked = append(w.asked, r)
	w.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+token {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if w.status != 0 {
		rw.WriteHeader(w.status)
		fmt.Fprintf(rw, `{"code":%d,"message":"refused by the world"}`, w.status)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v2/serviceAccounts/"+saID+"/accessKeys" {
		key := map[string]any{}
		for k, v := range map[string]any{"id": "ak-1", "keyId": "KEYID1", "secret": secret, "description": "evo login",
			"expiredAt": "2026-12-05T00:00:00Z", "createdAt": "2026-11-05T00:00:00Z", "serviceAccountId": saID} {
			key[w.key(k)] = v
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{w.key("accessKeys"): []any{key}})
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/api/v3/permissions" {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	n := 0
	if tok := r.URL.Query().Get("pageToken"); tok != "" {
		fmt.Sscanf(tok, "p%d", &n)
	}
	item := map[string]any{}
	for k, v := range map[string]any{"id": fmt.Sprintf("perm-%d", n), "roleName": "platform.project.admin",
		"primaryRoleId": "r-uuid", "roleId": "platform.project.admin", "resourceId": project, "subjectId": saID,
		"subjectType": "service_account", "expiresAt": "2026-12-05T00:00:00Z", "enabled": true,
		"roleType": "ROLE_TYPE_PRODUCT", "createdAt": "2026-11-05T00:00:00Z"} {
		item[w.key(k)] = v
	}
	out := map[string]any{w.key("permissions"): []any{item}}
	if n+1 < max(w.pages, 1) {
		out[w.key("nextPageToken")] = fmt.Sprintf("p%d", n+1)
	}
	_ = json.NewEncoder(rw).Encode(out)
}

func TestPermissions_WhitelistBothSpellingsEveryPage(t *testing.T) {
	for _, snake := range []bool{false, true} {
		w := &world{snake: snake, pages: 2}
		perms, err := w.client(t).Permissions(context.Background(), project, saID)
		if err != nil {
			t.Fatalf("snake=%v: %v", snake, err)
		}
		want := Permission{ID: "perm-1", RoleName: "platform.project.admin", RoleID: "r-uuid", ResourceID: project,
			SubjectID: saID, SubjectType: "service_account", ExpiresAt: "2026-12-05T00:00:00Z", Enabled: true}
		if len(perms) != 2 || perms[1] != want {
			t.Fatalf("snake=%v: permissions %+v, want the second %+v", snake, perms, want)
		}
		r := w.asked[len(w.asked)-1]
		if got := r.URL.Query().Get("filter"); got != "resource_id="+project+" AND subject_id="+saID {
			t.Errorf("filter %q: resource_id is required, the subject narrows it", got)
		}
		if b, _ := json.Marshal(perms); strings.Contains(string(b), token) {
			t.Errorf("the token left the client: %s", b)
		}
	}
}

// The parameters are the spec's: filter, pageSize, pageToken.
func TestPermissions_AsTheSpecNamesThem(t *testing.T) {
	w := &world{pages: 2}
	if _, err := w.client(t).Permissions(context.Background(), project, ""); err != nil {
		t.Fatal(err)
	}
	for _, r := range w.asked {
		for k := range r.URL.Query() {
			if k != "filter" && k != "pageSize" && k != "pageToken" {
				t.Errorf("parameter %q is not in the spec", k)
			}
		}
		if got := r.URL.Query().Get("filter"); got != "resource_id="+project {
			t.Errorf("filter %q without a subject", got)
		}
	}
}

// A list longer than the client's bound is an error that says so, never
// a list cut short (pager; «Риск», conclusion 22: a bound on IAM lists).
func TestPermissions_BoundedPages(t *testing.T) {
	w := &world{pages: MaxPages + 1}
	_, err := w.client(t).Permissions(context.Background(), project, saID)
	if err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("err %v, want the list named and refused", err)
	}
	if len(w.asked) != MaxPages {
		t.Errorf("asked %d pages, want %d", len(w.asked), MaxPages)
	}
}

// A value is never part of the expression: a filter value with a space,
// «AND», a quote or a line break is refused before any request (the filter
// takes only AND of key=value); the resource is required.
func TestPermissions_ValueCannotWidenTheExpression(t *testing.T) {
	w := &world{}
	c := w.client(t)
	for _, v := range []string{project + " AND subject_type=user", "a b", `x"`, "", "a\nb"} {
		if _, err := c.Permissions(context.Background(), v, ""); err == nil {
			t.Errorf("resource %q accepted", v)
		}
		if v == "" {
			continue
		}
		_, err := c.Permissions(context.Background(), project, v)
		if ce, ok := err.(*clerrors.CLIError); !ok || ce.Code != clerrors.CodeUsage {
			t.Errorf("subject %q: %v, want USAGE", v, err)
		}
	}
	if len(w.asked) != 0 {
		t.Errorf("%d requests sent for refused filters", len(w.asked))
	}
}

// Errors: 403 says the role, 429 has its own code; every other status is
// «iam API <status>: …» for the reason every client's status decides
// (internal/tools, TestStatusBeforeText_*). The token is in no error.
func TestErrors(t *testing.T) {
	for st, code := range map[int]string{
		http.StatusForbidden:       clerrors.CodeAPIError,
		http.StatusTooManyRequests: clerrors.CodeAPIRateLimited,
		http.StatusUnauthorized:    "",
		http.StatusBadRequest:      "",
		http.StatusNotFound:        "",
	} {
		w := &world{status: st}
		_, err := w.client(t).Permissions(context.Background(), project, saID)
		if err == nil {
			t.Errorf("%d: no error", st)
			continue
		}
		text := err.Error()
		if ce, ok := err.(*clerrors.CLIError); ok {
			text += ce.Hint
			if ce.Code != code {
				t.Errorf("%d: %s, want %q", st, ce.Code, code)
			}
		} else if code != "" {
			t.Errorf("%d: %v, want %s", st, err, code)
		}
		if strings.Contains(text, token) || !strings.Contains(err.Error(), fmt.Sprintf("iam API %d", st)) {
			t.Errorf("%d: %q", st, text)
		}
	}
}

// The list of keys carries each key's secret; what the client returns has
// no field for it (R-43). Both spellings; the path is the spec's.
func TestAccessKeys_NoSecret(t *testing.T) {
	for _, snake := range []bool{false, true} {
		w := &world{snake: snake}
		keys, err := w.client(t).AccessKeys(context.Background(), saID)
		if err != nil {
			t.Fatalf("snake=%v: %v", snake, err)
		}
		if len(keys) != 1 || keys[0] != (AccessKey{ID: "ak-1", KeyID: "KEYID1", ExpiredAt: "2026-12-05T00:00:00Z"}) {
			t.Fatalf("snake=%v: keys %+v", snake, keys)
		}
		if b, _ := json.Marshal(keys); strings.Contains(string(b), secret) || strings.Contains(string(b), token) {
			t.Fatalf("snake=%v: a secret left the client: %s", snake, b)
		}
	}
	// The service account's id is a segment of the path: anything but an
	// id is refused before the request.
	w := &world{}
	for _, v := range []string{"../permissions", "..", ".", "a/b", "", "x y", "a.b"} {
		if _, err := w.client(t).AccessKeys(context.Background(), v); err == nil {
			t.Errorf("service account %q accepted", v)
		}
	}
	if len(w.asked) != 0 {
		t.Errorf("%d requests for refused ids", len(w.asked))
	}
}

// Audit of 06.11 (B-5, 2 of 2): IAM read «resource_id=P+AND+subject_id=S»
// with «+» as itself, not a space, and refused it — «invalid filter
// format: "+subject_id=…+"». The spaces of a filter of two or more parts
// go as %20, which every server reads as a space; the raw query is what
// is checked, not its decoding by Go.
func TestPermissions_FilterSpacesAreNotPlus(t *testing.T) {
	w := &world{pages: 1}
	if _, err := w.client(t).Permissions(context.Background(), project, saID); err != nil {
		t.Fatal(err)
	}
	for _, r := range w.asked {
		raw := r.URL.RawQuery
		if strings.Contains(raw, "+") || !strings.Contains(raw, "filter=resource_id%3D"+project+"%20AND%20subject_id%3D"+saID) {
			t.Errorf("raw query %q: the spaces of the filter are not %%20", raw)
		}
	}
}

func TestPermissionsRequireCompleteBoundedResponse(t *testing.T) {
	const limit = 4 << 20
	const permissions = `{"permissions":[]}`
	for _, n := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// Flush first: the body limit must work with no Content-Length.
				w.(http.Flusher).Flush()
				fmt.Fprint(w, permissions, strings.Repeat(" ", n-len(permissions)))
			}))
			defer srv.Close()
			_, err := New(staticToken{}, srv.URL).Permissions(context.Background(), project, saID)
			if (err == nil) != (n == limit) {
				t.Fatalf("body length %d: %v", n, err)
			}
		})
	}
}

func TestServiceAccounts_DoesNotReturnPartialIdentityList(t *testing.T) {
	const first = `{"service_accounts":[{"id":"one","name":"first"}],"next_page_token":"p2"}`
	for _, tc := range []struct {
		name, last    string
		status, count int
	}{
		{"camel continuation", `{"serviceAccounts":[{"id":"two","name":"second"}]}`, 200, 2},
		{"omitted empty", `{}`, 200, 1}, {"explicit empty", `{"serviceAccounts":[]}`, 200, 1},
		{"null root", "null", 200, -1}, {"empty root", "", 200, -1}, {"null explicit", `{"service_accounts":null}`, 200, -1},
		{"wrong token", `{"serviceAccounts":[],"next_page_token":false}`, 200, -1},
		{"item null", `{"serviceAccounts":[null]}`, 200, -1},
		{"missing id", `{"serviceAccounts":[{"name":"second"}]}`, 200, -1},
		{"malformed name", `{"serviceAccounts":[{"id":"two","name":null}]}`, 200, -1},
		{"ignored token", `{"serviceAccounts":[{"id":"one","name":"first"}]}`, 200, -1},
		{"loop", `{"serviceAccounts":[{"id":"two","name":"second"}],"nextPageToken":"p2"}`, 200, -1},
		{"lost continuation", "{}", 404, -1}, {"partial HTTP", "{}", 206, -1},
		{"empty intermediate then success", `{"service_accounts":[],"next_page_token":"p3"}`, 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("pageToken") {
				case "":
					fmt.Fprint(w, first)
				case "p2":
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.last)
				case "p3":
					fmt.Fprint(w, `{"service_accounts":[{"id":"two","name":"second"}]}`)
				default:
					t.Error("unexpected token")
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			got, err := New(staticToken{}, srv.URL).ServiceAccounts(t.Context(), project, "")
			if tc.count < 0 {
				var ce *clerrors.CLIError
				if !errors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || got != nil {
					t.Fatalf("accounts=%v, err=%v", got, err)
				}
				return
			}
			if err != nil || len(got) != tc.count || got[0].Name != "first" || tc.count == 2 && got[1].ID != "two" {
				t.Fatalf("accounts=%v, err=%v", got, err)
			}
		})
	}
}

func TestLists_RefuseRowsThatCannotIdentifyTheKeyPermissionRoleOrAction(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		call       func(*Client) error
	}{
		{"permissions", `{"permissions":[{}]}`, func(c *Client) error { _, e := c.RolePermissions(t.Context(), project, saID, "viewer"); return e }},
		{"permission primaryRoleId number", `{"permissions":[{"id":"p1","roleName":"viewer","primaryRoleId":123,"enabled":true}]}`, func(c *Client) error { _, e := c.RolePermissions(t.Context(), project, saID, "viewer"); return e }},
		{"permission primaryRoleId bool", `{"permissions":[{"id":"p1","roleName":"viewer","primaryRoleId":true,"enabled":true}]}`, func(c *Client) error { _, e := c.RolePermissions(t.Context(), project, saID, "viewer"); return e }},
		{"permission primaryRoleId object", `{"permissions":[{"id":"p1","roleName":"viewer","primaryRoleId":{"id":"r1"},"enabled":true}]}`, func(c *Client) error { _, e := c.RolePermissions(t.Context(), project, saID, "viewer"); return e }},
		{"permission primaryRoleId null", `{"permissions":[{"id":"p1","roleName":"viewer","primaryRoleId":null,"enabled":true}]}`, func(c *Client) error { _, e := c.RolePermissions(t.Context(), project, saID, "viewer"); return e }},
		{"permission primary_role_id wrong type", `{"permissions":[{"id":"p1","role_name":"viewer","primary_role_id":42,"enabled":true}]}`, func(c *Client) error { _, e := c.Permissions(t.Context(), project, saID); return e }},
		{"access keys", `{"accessKeys":[{"id":"one","key_id":null}]}`, func(c *Client) error { _, e := c.AccessKeys(t.Context(), saID); return e }},
		{"access-key continuation", `{"accessKeys":[],"next_page_token":"later"}`, func(c *Client) error { _, e := c.AccessKeys(t.Context(), saID); return e }},
		{"actions", `{"actions":[{"name":" "}]}`, func(c *Client) error { _, e := c.Actions(t.Context()); return e }},
		{"role lookup", `{"roles":[{"name":"viewer","id":" "}]}`, func(c *Client) error { _, e := c.RoleID(t.Context(), "customer", "viewer"); return e }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.body) }))
			defer srv.Close()
			var ce *clerrors.CLIError
			if err := tc.call(New(staticToken{}, srv.URL)); !errors.As(err, &ce) || ce.Code != clerrors.CodeAPIError {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestIAMReadProjections_OnlyRequireTheIdentityUsed(t *testing.T) {
	// These are three independent list projections. Privileged login and
	// read-only key inspection use different fields of the same APIs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/serviceAccounts":
			if r.URL.Query().Get("filter") == "name=unexpected" {
				fmt.Fprint(w, `{"service_accounts":[{"id":"another-account","name":"another"}]}`)
			} else {
				fmt.Fprint(w, `{"service_accounts":[{"id":"account-without-name"}]}`)
			}
		case "/api/v3/permissions":
			fmt.Fprint(w, `{"permissions":[{"role_name":"viewer","enabled":true},{"roleName":"reader","enabled":true}]}`)
		case "/api/v2/serviceAccounts/" + saID + "/accessKeys":
			fmt.Fprint(w, `{"access_keys":[{"key_id":"key","expired_at":"sample-time"}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New(staticToken{}, srv.URL)
	accounts, err := c.ServiceAccounts(t.Context(), project, "")
	if err != nil || len(accounts) != 1 || accounts[0] != (ServiceAccount{ID: "account-without-name"}) {
		t.Errorf("list account: %+v, %v", accounts, err)
	}
	roles, err := c.Permissions(t.Context(), project, saID)
	if err != nil || len(roles) != 2 || roles[0].RoleName != "viewer" || roles[1].RoleName != "reader" {
		t.Errorf("inspect roles: %+v, %v", roles, err)
	}
	keys, err := c.AccessKeys(t.Context(), saID)
	if err != nil || len(keys) != 1 || keys[0] != (AccessKey{KeyID: "key", ExpiredAt: "sample-time"}) {
		t.Errorf("inspect key term: %+v, %v", keys, err)
	}
	var ce *clerrors.CLIError
	if got, err := c.ServiceAccounts(t.Context(), project, "by-name"); !errors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || got != nil {
		t.Errorf("account name check: %+v, %v", got, err)
	}
	if got, err := c.ServiceAccounts(t.Context(), project, "unexpected"); !errors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || got != nil {
		t.Errorf("ignored name filter: %+v, %v", got, err)
	}
	if got, err := c.RolePermissions(t.Context(), project, saID, "viewer"); !errors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || got != nil {
		t.Errorf("permission ID for grant: %+v, %v", got, err)
	}
}

// A client deadline can expire after the HTTP header and complete-looking
// JSON arrive, while the caller's original context remains live.
func TestPermissionsClientTimeoutWhileReadingBody(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			sent := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprint(w, `{"permissions":[]}`)
				w.(http.Flusher).Flush()
				close(sent)
				<-r.Context().Done()
			}))
			defer srv.Close()
			c := New(staticToken{}, srv.URL)
			c.http.Timeout = time.Second
			ctx := context.Background()
			_, err := c.Permissions(ctx, project, saID)
			select {
			case <-sent:
			default:
				t.Fatal("request timed out before the response body")
			}
			var apiErr *clerrors.CLIError
			if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &apiErr) || StatusOf(err) != 0 {
				t.Fatalf("client deadline during body read: %T %v", err, err)
			}
		})
	}
}

func TestRoleID_MissingRoleLocalizedPlainErrorInBothLanguages(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"roles":[]}`)
	}))
	defer srv.Close()
	c := New(staticToken{}, srv.URL)

	for _, tc := range []struct {
		lang string
		want string
	}{
		{lang: i18n.EN, want: "iam: no product role platform.project.admin"},
		{lang: i18n.RU, want: "iam: продуктовая роль platform.project.admin не найдена"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			_, err := c.RoleID(t.Context(), "customer", "platform.project.admin")
			if err == nil {
				t.Fatalf("want error, got nil")
			}
			var ce *clerrors.CLIError
			if errors.As(err, &ce) {
				t.Fatalf("want plain error so login refused() preserves API_ERROR and hint, got *CLIError(%q): %v", ce.Code, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
