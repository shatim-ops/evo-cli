// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// Все ID выдуманы; формы ответов — как у живого API (api-probe #5).
const (
	fakeProject = "00000000-0000-0000-0000-0000000000f1"
	fakeCluster = "00000000-0000-0000-0000-0000000000c1"
	addonToken  = "fixture-iam-token-addons"
)

type addonAPI struct {
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func (a *addonAPI) last() *http.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reqs[len(a.reqs)-1]
}

func newAddonAPI(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) (*Client, *addonAPI) {
	t.Helper()
	rec := &addonAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, r)
		rec.body = append(rec.body, string(b))
		rec.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(addonToken, fakeProject, srv.URL), rec
}

// Каталог читается по страницам до пустого nextPageToken; projectId — в
// camelCase и только он (без него API отвечает 400).
func TestListAddons_Paged(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v3/addons" || q.Get("projectId") != fakeProject || q.Get("project_id") != "" || q.Get("pageSize") != "100" {
			http.Error(w, `{"message":"bad request"}`, 400)
			return
		}
		switch q.Get("pageToken") {
		case "":
			_, _ = io.WriteString(w, `{"addons":[{"name":"cert-manager","displayName":"Cert Manager","description":"TLS","categories":["Безопасность"],"isBillable":false,"createdAt":"2024-01-01T00:00:00Z"}],"nextPageToken":"p2"}`)
		case "p2":
			_, _ = io.WriteString(w, `{"addons":[{"name":"traefik","displayName":"Traefik","categories":["Сети"],"isBillable":true}],"nextPageToken":""}`)
		default:
			http.Error(w, "unexpected token", 400)
		}
	})
	got, err := cli.ListAddons(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "cert-manager" || got[0].Categories[0] != "Безопасность" ||
		got[0].IsBillable == nil || *got[0].IsBillable ||
		got[1].IsBillable == nil || !*got[1].IsBillable {
		t.Fatalf("addons: %+v", got)
	}
	if n := len(rec.reqs); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
	if h := rec.last().Header.Get("Authorization"); h != "Bearer "+addonToken {
		t.Errorf("Authorization: %q", h)
	}
}

// Сервер, который отдаёт один и тот же токен, не зацикливает клиент: два
// запроса и ошибка «список не полон» (break r4, R4-6; раньше повтор молча
// заканчивал список).
func TestListAddons_RepeatedTokenIsError(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"addons":[{"name":"a"}],"nextPageToken":"same"}`)
	})
	if _, err := cli.ListAddons(context.Background()); err == nil || !strings.Contains(err.Error(), `"same"`) {
		t.Fatalf("err = %v", err)
	}
	if n := len(rec.reqs); n != 2 {
		t.Errorf("%d requests, want 2 (stop at the repeated token)", n)
	}
}

func TestListAddons_IsBillableOptional(t *testing.T) {
	cli, _ := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"addons":[
			{"name":"unknown-addon","displayName":"Unknown Addon"},
			{"name":"free-addon","displayName":"Free Addon","isBillable":false},
			{"name":"paid-addon","displayName":"Paid Addon","isBillable":true}
		]}`)
	})
	got, err := cli.ListAddons(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("addons len = %d, want 3: %+v", len(got), got)
	}
	if got[0].Name != "unknown-addon" || got[0].IsBillable != nil {
		t.Errorf("omitted isBillable: got %v, want nil", got[0].IsBillable)
	}
	if got[1].Name != "free-addon" || got[1].IsBillable == nil || *got[1].IsBillable {
		t.Errorf("isBillable=false: got %v, want false", got[1].IsBillable)
	}
	if got[2].Name != "paid-addon" || got[2].IsBillable == nil || !*got[2].IsBillable {
		t.Errorf("isBillable=true: got %v, want true", got[2].IsBillable)
	}
}

func TestListAddons_Error(t *testing.T) {
	cli, _ := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"message":"projectId is required"}`)
	})
	if _, err := cli.ListAddons(context.Background()); err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "projectId is required") {
		t.Fatalf("err = %v", err)
	}
}

// Релизы: схема — строкой, readyWorkers — числом или строкой (int64 в
// protojson), режим с префиксом SUPPORT_MODE_.
func TestGetAddonReleases(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = io.WriteString(w, `{"releases":[{"addonVersion":"1.0.0","appVersion":"v1.14.0","addonNamespace":"cert-manager","configurationSchema":"{\"type\":\"object\"}","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}],"nextPageToken":"n"}`)
			return
		}
		// Живой API 16.10: addonNamespace повторяет addonVersion.
		_, _ = io.WriteString(w, `{"releases":[{"addonVersion":"0.9.0-sbc.0","addonNamespace":"0.9.0-sbc.0","appVersion":"v1.13.0","mode":"SUPPORT_MODE_END_OF_LIFE","requirements":{"readyWorkers":"2"}},`+
			`{"addonVersion":"1","addonNamespace":"1","appVersion":"v1.12.0"},`+
			// Версия с «v» и без неё — одна и та же (как в parseSemver).
			`{"addonVersion":"2-sbc.0","addonNamespace":"2","appVersion":"v2"}]}`)
	})
	got, err := cli.GetAddonReleases(context.Background(), "cert-manager")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("releases: %+v", got)
	}
	r := got[0]
	if r.AppVersion != "v1.14.0" || r.AddonNamespace != "cert-manager" || r.ConfigurationSchema != `{"type":"object"}` ||
		r.Requirements.KubeVersions != ">=1.26.0-0" || r.Requirements.ReadyWorkers != 1 || NormalizeMode(r.Mode) != ModeActive {
		t.Errorf("release 0: %+v", r)
	}
	if got[1].AddonNamespace != "" || got[2].AddonNamespace != "" || got[3].AddonNamespace != "" {
		t.Errorf("a version-shaped addonNamespace kept: %q, %q, %q", got[1].AddonNamespace, got[2].AddonNamespace, got[3].AddonNamespace)
	}
	if got[1].Requirements.ReadyWorkers != 2 {
		t.Errorf("readyWorkers as a string: %+v", got[1].Requirements)
	}
	if p := rec.reqs[0].URL.Path; p != "/v3/addons/cert-manager" {
		t.Errorf("path %q", p)
	}
}

// Имя плагина из аргументов агента не уводит запрос на другой путь.
func TestGetAddonReleases_EscapesName(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"releases":[]}`)
	})
	_, _ = cli.GetAddonReleases(context.Background(), "../clusters")
	if p := rec.last().URL.EscapedPath(); p != "/v3/addons/..%2Fclusters" {
		t.Errorf("escaped path %q", p)
	}
}

// Установка: тело по спецификации; ответ — операция (как у других
// изменений mk8s) или сам ClusterAddon.
func TestCreateClusterAddon(t *testing.T) {
	answer := `{"id":"op-1","resourceId":"ca-1","done":false}`
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v3/clusterAddons" {
			http.Error(w, "unexpected", 400)
			return
		}
		_, _ = io.WriteString(w, answer)
	})
	req := CreateClusterAddonReq{ClusterID: fakeCluster, Name: "cert-manager", AppVersion: "v1.14.0",
		AddonConfiguration: `{"replicas":2,"name":"{{clusterName}}"}`, ResolveMode: "RESOLVE_CONFLICTS_MODE_NONE"}
	res, err := cli.CreateClusterAddon(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.OperationID != "op-1" || res.ID != "ca-1" {
		t.Errorf("operation answer: %+v", res)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(rec.body[0]), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"clusterId": fakeCluster, "name": "cert-manager", "appVersion": "v1.14.0",
		"addonConfiguration": `{"replicas":2,"name":"{{clusterName}}"}`, "resolveMode": "RESOLVE_CONFLICTS_MODE_NONE"}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, body[k], v)
		}
	}
	if rec.last().URL.Query().Get("projectId") != fakeProject {
		t.Errorf("no projectId: %s", rec.last().URL.RawQuery)
	}

	// Операция без done и resourceId (protojson опускает done:false) —
	// всё равно операция, а не плагин (ревью Fable на #82).
	answer = `{"id":"op-2"}`
	res, err = cli.CreateClusterAddon(context.Background(), req)
	if err != nil || res.OperationID != "op-2" || res.ID != "" {
		t.Errorf("bare operation answer: %+v, %v", res, err)
	}
	rec.body = rec.body[:1]
	// Плагин с одним name — плагин, не операция (ревью Grok на #82);
	// пустой ответ — ошибка, а не «installing» без id.
	answer = `{"id":"ca-3","name":"x"}`
	if res, err = cli.CreateClusterAddon(context.Background(), req); err != nil || res.ID != "ca-3" || res.OperationID != "" {
		t.Errorf("addon with a name only: %+v, %v", res, err)
	}
	answer = `{}`
	if _, err = cli.CreateClusterAddon(context.Background(), req); err == nil {
		t.Error("empty answer accepted")
	}
	// Ошибка без id: текст API не теряется (ревью Grok на #82).
	answer = `{"done":true,"error":{"message":"boom"}}`
	if _, err = cli.CreateClusterAddon(context.Background(), req); err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "may have started") {
		t.Errorf("error without id: %v", err)
	}
	rec.body = rec.body[:1]

	answer = `{"id":"ca-2","status":"CLUSTER_ADDON_STATUS_INSTALLING"}`
	res, err = cli.CreateClusterAddon(context.Background(), CreateClusterAddonReq{ClusterID: fakeCluster, Name: "x", AppVersion: "1"})
	if err != nil || res.ID != "ca-2" || res.OperationID != "" || res.Status != "CLUSTER_ADDON_STATUS_INSTALLING" {
		t.Errorf("cluster addon answer: %+v, %v", res, err)
	}
	// resolveMode обязателен (живой API 16.10: 400 «must be specified»):
	// без него уходит NONE; пустая конфигурация не уходит.
	if strings.Contains(rec.body[1], "addonConfiguration") || !strings.Contains(rec.body[1], `"resolveMode":"RESOLVE_CONFLICTS_MODE_NONE"`) {
		t.Errorf("body: %s", rec.body[1])
	}

	answer = `{"id":"op-3","done":true,"error":{"code":9,"message":"no ready workers"}}`
	if _, err := cli.CreateClusterAddon(context.Background(), req); err == nil || !strings.Contains(err.Error(), "no ready workers") {
		t.Errorf("failed operation: %v", err)
	}
}

func TestListClusterAddons_ByCluster(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"clusterAddons":[{"id":"ca-1","name":"cert-manager","status":"INSTALLED"}]}`)
	})
	got, err := cli.ListClusterAddons(context.Background(), fakeCluster)
	if err != nil || len(got) != 1 || got[0]["name"] != "cert-manager" {
		t.Fatalf("%v, %v", got, err)
	}
	q := rec.last().URL.Query()
	if q.Get("clusterId") != fakeCluster || q.Get("projectId") != fakeProject {
		t.Errorf("query %s", rec.last().URL.RawQuery)
	}
}

func TestListAddons_ContextErrorsLocalized(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	cli, _ := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request %s %s with expired context", r.Method, r.URL.Path)
	})

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Time{})
			defer cancelExpired()
			_, err := cli.ListAddons(expiredCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: err=%v, want context.DeadlineExceeded", err)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeAPIUnreachable {
				t.Fatalf("deadline: reason=%q, want %q (err=%v)", got, clierrors.CodeAPIUnreachable, err)
			}
			wantSub := i18n.T("timed out calling mk8s /v3/addons", "истекло время ожидания ответа mk8s /v3/addons")
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("deadline: err=%q, want substring %q", err.Error(), wantSub)
			}
			if lang == i18n.RU && strings.Contains(err.Error(), "context deadline exceeded") {
				t.Errorf("deadline: raw English leaked in ru error: %q", err.Error())
			}

			canceledCtx, cancelNow := context.WithCancel(context.Background())
			cancelNow()
			_, err = cli.ListAddons(canceledCtx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled: err=%v, want context.Canceled", err)
			}
			if got := clierrors.Reason(err); got != clierrors.ReasonInterrupted {
				t.Fatalf("canceled: reason=%q, want %q (err=%v)", got, clierrors.ReasonInterrupted, err)
			}
		})
	}
}

func TestListAddons_ClientTimeoutAndInFlightCancelLocalized(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			// http.Client.Timeout fires while caller ctx is still live.
			cli := New("fixture-iam-token-addon-status", "proj", srv.URL)
			cli.http.Timeout = 30 * time.Millisecond
			_, err := cli.ListAddons(context.Background())
			if err == nil {
				t.Fatal("client timeout: expected error, got nil")
			}
			var ne interface{ Timeout() bool }
			if !errors.As(err, &ne) || !ne.Timeout() {
				t.Errorf("client timeout: expected net timeout cause preserved, got %v", err)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeAPIUnreachable {
				t.Fatalf("client timeout: reason=%q, want %q (err=%v)", got, clierrors.CodeAPIUnreachable, err)
			}
			wantTimeout := i18n.T("timed out calling mk8s /v3/addons", "истекло время ожидания ответа mk8s /v3/addons")
			if !strings.Contains(err.Error(), wantTimeout) {
				t.Errorf("client timeout: err=%q, want substring %q", err.Error(), wantTimeout)
			}
			for _, bad := range []string{srv.URL, "Client.Timeout", "awaiting headers", "context deadline exceeded"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("client timeout: leaked %q in %q", bad, err.Error())
				}
			}

			// Explicit context cancellation while HTTP request is in flight.
			cliCancel := New("fixture-iam-token-addon-cancel", "proj", srv.URL)
			cCtx, cCancel := context.WithCancel(context.Background())
			time.AfterFunc(25*time.Millisecond, cCancel)
			_, err = cliCancel.ListAddons(cCtx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("in-flight cancel: err=%v, want context.Canceled", err)
			}
			if got := clierrors.Reason(err); got != clierrors.ReasonInterrupted {
				t.Fatalf("in-flight cancel: reason=%q, want %q (err=%v)", got, clierrors.ReasonInterrupted, err)
			}
			wantCancel := i18n.T("mk8s request cancelled", "запрос к mk8s отменён")
			if !strings.Contains(err.Error(), wantCancel) {
				t.Errorf("in-flight cancel: err=%q, want substring %q", err.Error(), wantCancel)
			}
			if strings.Contains(err.Error(), srv.URL) {
				t.Errorf("in-flight cancel: leaked URL %q in %q", srv.URL, err.Error())
			}
		})
	}
}

// TestCreateClusterAddon_FailedOperationSanitizedAndTypedAPIError verifies the
// contract for failed CreateClusterAddon operations: the error keeps the
// uncoded legacy ReasonGeneral/ExitGeneral classification while fully hiding
// secret tokens, Bearer credentials, and raw JSON payloads in both EN and RU.
func TestCreateClusterAddon_FailedOperationSanitizedAndTypedAPIError(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const secretToken = "mk8s-secret-token-canary-9876543210"
	const bearerCanary = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.secret-sig-canary"

	for _, tc := range []struct {
		name     string
		body     string
		wantOpID string
		wantEN   string
		wantRU   string
		redacted bool
	}{
		{
			name:     "with_operation_id_sanitized_message",
			body:     `{"id":"op-9","done":true,"error":{"code":9,"message":"quota exceeded"}}`,
			wantOpID: "op-9",
			wantEN:   `mk8s operation "op-9" failed: quota exceeded`,
			wantRU:   `операция mk8s "op-9" завершилась ошибкой: quota exceeded`,
		},
		{
			name:     "with_operation_id_secret_redacted",
			body:     `{"id":"op-9","done":true,"error":{"code":9,"message":"install rejected for Bearer ` + bearerCanary + ` and ` + secretToken + `"}}`,
			wantOpID: "op-9",
			wantEN:   `mk8s operation "op-9" failed: [response body redacted]`,
			wantRU:   `операция mk8s "op-9" завершилась ошибкой: [тело ответа скрыто]`,
			redacted: true,
		},
		{
			name:     "without_operation_id_secret_redacted",
			body:     `{"error":{"code":9,"message":"upstream refused token ` + secretToken + `"}}`,
			wantEN:   "unexpected answer of POST /v3/clusterAddons: no operation or addon id: [response body redacted]",
			wantRU:   "неожиданный ответ POST /v3/clusterAddons: нет ID операции или дополнения: [тело ответа скрыто]",
			redacted: true,
		},
	} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()

				cli := New(secretToken, fakeProject, srv.URL)
				res, err := cli.CreateClusterAddon(context.Background(), CreateClusterAddonReq{
					ClusterID: fakeCluster, Name: "cert-manager", AppVersion: "v1.14.0",
				})
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if got := clierrors.Reason(err); got != clierrors.ReasonGeneral {
					t.Errorf("reason = %q, want %q (uncoded legacy contract, err=%v)", got, clierrors.ReasonGeneral, err)
				}
				if got := clierrors.ExitCode(err); got != clierrors.ExitGeneral {
					t.Errorf("exit code = %d, want %d (err=%v)", got, clierrors.ExitGeneral, err)
				}
				if tc.wantOpID != "" && (res == nil || res.OperationID != tc.wantOpID) {
					t.Errorf("res = %+v, want OperationID=%q", res, tc.wantOpID)
				}
				want := tc.wantEN
				if lang == i18n.RU {
					want = tc.wantRU
				}
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want substring %q", err.Error(), want)
				}
				for _, leak := range []string{secretToken, bearerCanary, `{"code":9`} {
					if strings.Contains(err.Error(), leak) {
						t.Errorf("err leaked raw/secret payload %q: %q", leak, err.Error())
					}
				}
			})
		}
	}
}

func TestMK8sErrors_MaskPasswordSecretsAndStripControlChars(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		authToken   = "mk8s-active-bearer-998877"
		bearerLeak  = "mk8s-bearer-canary-112233"
		passLeak    = "mk8s-pass-secret-445566"
		secretLeak  = "mk8s-secret-val-778899"
		tokenLeak   = "mk8s-raw-val-334455"
		apiKeyLeak  = "mk8s-apikey-val-667788"
		keyDataLeak = "LS0tLS1CRUdJTi1QUklWQVRFDUtFWS1DQU5BUlk5OTg4"
		certLeak    = "LS0tLS1CRUdJTi1DRVJUSUZJQ0FURS1DQU5BUlk3NzY2"
		caLeak      = "LS0tLS1CRUdJTi1DQS1DQU5BUlk1NTQ0"
		privKeyLeak = "mk8s-privkey-canary-123123"
		accKeyLeak  = "mk8s-acckey-canary-456456"
		secKeyLeak  = "mk8s-seckey-canary-789789"
	)

	payloads := []struct {
		name         string
		body         string
		leaks        []string
		wantExact    []string
		allowOmitted bool
	}{
		{
			name:         "bearer_password_secret_apikey",
			body:         `{"message":"bad request \u001b[31mred\u001b[0m \u0007\r\nBearer ` + bearerLeak + ` password=` + passLeak + ` secret=` + secretLeak + ` api_key=` + apiKeyLeak + `"}`,
			leaks:        []string{authToken, bearerLeak, passLeak, secretLeak, apiKeyLeak},
			wantExact:    []string{"Bearer [REDACTED]", "password=[REDACTED]", "secret=[REDACTED]", "api_key=[REDACTED]"},
			allowOmitted: false,
		},
		{
			name:         "token_assignment",
			body:         `{"message":"bad request \u001b[31mred\u001b[0m \u0007\r\ntoken=` + tokenLeak + ` password=` + passLeak + `"}`,
			leaks:        []string{authToken, tokenLeak, passLeak},
			wantExact:    []string{"token=[REDACTED]", "password=[REDACTED]"},
			allowOmitted: false,
		},
		{
			name:         "message_authorization_bearer",
			body:         `{"message":"Authorization: Bearer ` + bearerLeak + `"}`,
			leaks:        []string{authToken, bearerLeak},
			wantExact:    []string{"Authorization: Bearer [REDACTED]"},
			allowOmitted: false,
		},
		{
			name:         "kubeconfig_fields_in_message",
			body:         `{"message":"invalid kubeconfig client-key-data: ` + keyDataLeak + ` client-certificate-data: ` + certLeak + ` certificate-authority-data: ` + caLeak + ` private_key: ` + privKeyLeak + ` access_key: ` + accKeyLeak + ` secret_key: ` + secKeyLeak + `"}`,
			leaks:        []string{authToken, keyDataLeak, certLeak, caLeak, privKeyLeak, accKeyLeak, secKeyLeak},
			wantExact:    []string{"client-key-data: [REDACTED]", "client-certificate-data: [REDACTED]", "certificate-authority-data: [REDACTED]", "private_key: [REDACTED]", "access_key: [REDACTED]", "secret_key: [REDACTED]"},
			allowOmitted: false,
		},
		{
			name:         "json_detail_and_token_without_message",
			body:         `{"detail":"cluster spec rejected","token":"` + tokenLeak + `","client-key-data":"` + keyDataLeak + `"}`,
			leaks:        []string{authToken, tokenLeak, keyDataLeak},
			wantExact:    []string{"cluster spec rejected"},
			allowOmitted: true,
		},
		{
			name:         "invalid_json_with_secret",
			body:         `{"detail":"malformed","token":"` + tokenLeak + `", "client-key-data": "` + keyDataLeak + `"`,
			leaks:        []string{authToken, tokenLeak, keyDataLeak},
			wantExact:    []string{`"[REDACTED]"`},
			allowOmitted: true,
		},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, op := range []string{"list", "get"} {
			for _, tc := range payloads {
				t.Run(op+"/"+lang+"/"+tc.name, func(t *testing.T) {
					i18n.SetLang(lang)
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, tc.body)
					}))
					defer srv.Close()

					cli := New(authToken, fakeProject, srv.URL)
					var err error
					if op == "list" {
						_, err = cli.ListClusters(context.Background())
					} else {
						_, err = cli.GetCluster(context.Background(), fakeCluster)
					}
					if err == nil {
						t.Fatalf("expected error from %s, got nil", op)
					}
					text := err.Error()
					for _, leak := range tc.leaks {
						if strings.Contains(text, leak) {
							t.Errorf("%s/%s leaked secret %q in %q", op, lang, leak, text)
						}
					}
					for _, ctrl := range []string{"\x1b", "\x07", "\r", "\n"} {
						if strings.Contains(text, ctrl) {
							t.Errorf("%s/%s retained control char %q in %q", op, lang, ctrl, text)
						}
					}
					if tc.allowOmitted && (strings.Contains(text, "[response body redacted]") || strings.Contains(text, "[тело ответа скрыто]")) {
						return
					}
					for _, want := range tc.wantExact {
						if !strings.Contains(text, want) {
							t.Errorf("%s/%s missing masked marker %q in %q", op, lang, want, text)
						}
					}
				})
			}
		}
	}
}
