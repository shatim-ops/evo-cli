// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// Дерево k8s: addons, addon-versions, add-addon на поддельном mk8s (формы
// каталога — как у живого API, api-probe #5). Все UUID выдуманы.

const addonClusterID = "00000000-0000-0000-0000-0000000000e1"

// The list and get endpoints return the same node pool; the tools project
// a summary or a detailed card from it.
const addonNodePool = `{"id":"` + parityVM + `","clusterId":"` + addonClusterID + `","name":"pool-1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING",
			"scalePolicy":{"fixedScale":{"count":2}},"machineConfiguration":{"flavor":{"name":"k8s-2-4","cpu":2,"ram":4},"disk":{"size":20,"typeName":"SSD"}},
			"networkConfiguration":{"nodesSubnetId":"00000000-0000-4000-8000-0000000005b1","securityGroupId":"00000000-0000-4000-8000-0000000005c1"},"autoRepair":{"enabled":true}}`

// addonAPI отвечает вместо mk8s.api.cloud.ru и запоминает тела POST.
type addonAPI struct {
	mu    sync.Mutex
	posts []string
}

func (a *addonAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.URL.Host != "mk8s.api.cloud.ru" || r.URL.Query().Get("projectId") == "" && r.URL.Query().Get("project_id") == "":
		http.Error(w, `{"message":"unexpected"}`, 400)
	case r.URL.Path == "/v3/addons":
		_, _ = io.WriteString(w, `{"addons":[
			{"name":"cert-manager","displayName":"Cert Manager","description":"TLS-сертификаты","categories":["Безопасность"],"isBillable":false},
			{"name":"traefik","displayName":"Traefik Ingress","categories":["Сети"],"isBillable":false},
			{"name":"gpu-operator","displayName":"GPU Operator","categories":["AI","Мониторинг"],"isBillable":true}]}`)
	case r.URL.Path == "/v3/addons/cert-manager":
		_, _ = io.WriteString(w, `{"releases":[
			{"addonVersion":"1.0.0","appVersion":"v1.13.0","addonNamespace":"cert-manager","mode":"SUPPORT_MODE_END_OF_SUPPORT","requirements":{"kubeVersions":">=1.25.0-0"}},
			{"addonVersion":"1.1.0","appVersion":"v1.14.0","addonNamespace":"cert-manager","configurationSchema":"{\"type\":\"object\",\"properties\":{\"replicas\":{\"type\":\"integer\"}}}","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}]}`)
	case r.URL.Path == "/v3/addons/gpu-operator":
		_, _ = io.WriteString(w, `{"releases":[
			{"addonVersion":"2.0.0","appVersion":"v24.3.0","addonNamespace":"gpu-operator","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}]}`)
	case r.URL.Path == "/v3/clusters" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"clusters":[]}`)
	case r.URL.Path == "/v3/clusters/"+addonClusterID:
		_, _ = io.WriteString(w, `{"id":"`+addonClusterID+`","name":"k8s-dev","version":"v1.31.4","projectId":"`+pvProject+`"}`)
	case r.URL.Path == "/v3/clusters/"+parityVM:
		// The cluster the operation of the parity world is of (jsonOp):
		// k8s_operation reads it for resource_status.
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"k8s-dev","version":"v1.31.4","status":"RUNNING","projectId":"`+pvProject+`"}`)
	case r.URL.Path == "/v3/nodePools/"+parityVM && (r.Method == http.MethodPatch || r.Method == http.MethodDelete):
		// The scale and the delete of the pool below: its operation.
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","resourceId":"`+parityVM+`","done":false}`)
	case r.URL.Path == "/v3/nodePools/"+parityVM:
		// The node pool k8s_nodepool_get reads.
		_, _ = io.WriteString(w, addonNodePool)
	case r.URL.Path == "/v3/nodePools" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"nodePools":[`+addonNodePool+`]}`)
	case r.URL.Path == "/v3/clusterAddons" && r.Method == http.MethodGet:
		http.Error(w, `{"message":"bad request"}`, 400)
	case r.URL.Path == "/v3/clusterAddons" && r.Method == http.MethodPost:
		b, _ := io.ReadAll(r.Body)
		a.posts = append(a.posts, string(b))
		_, _ = io.WriteString(w, `{"id":"op-7","resourceId":"ca-7","done":false}`)
	default:
		http.Error(w, `{"message":"not found"}`, 404)
	}
	return w.Result(), nil
}

func withAddonAPI(t *testing.T) *addonAPI {
	t.Helper()
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	api := &addonAPI{}
	oldRT := httpretry.DefaultBase
	httpretry.DefaultBase = api
	old := toolEngine
	stoppedClock(t)
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := buildEngine(o)
		if err != nil {
			return nil, err
		}
		e.Auth = previewToken{}
		return e, nil
	}
	t.Cleanup(func() { toolEngine, httpretry.DefaultBase = old, oldRT })
	return api
}

func TestK8sNodePools_ListAndGetDescribeSamePool(t *testing.T) {
	withAddonAPI(t)
	out, errOut, code := execCLI(t, "--json", "k8s", "nodepools", addonClusterID)
	var list struct {
		Pools []map[string]any `json:"node_pools"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list.Pools) != 1 {
		t.Fatalf("nodepools: exit %d, %s %s", code, out, errOut)
	}
	id, _ := list.Pools[0]["id"].(string)
	out, errOut, code = execCLI(t, "--json", "k8s", "nodepool-get", id)
	var card map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &card) != nil {
		t.Fatalf("nodepool-get: exit %d, %s %s", code, out, errOut)
	}
	for field, want := range map[string]any{
		"id": parityVM, "name": "pool-1", "status": "OBJECT_STATUS_RUNNING",
		"version": "v1.31.4", "desired": float64(2), "flavor": "k8s-2-4",
	} {
		if list.Pools[0][field] != want || card[field] != want {
			t.Errorf("%s: list=%v card=%v want=%v", field, list.Pools[0][field], card[field], want)
		}
	}
	if card["cluster_id"] != addonClusterID {
		t.Errorf("cluster_id: card=%v want=%s", card["cluster_id"], addonClusterID)
	}
	if untrusted, _ := card["_untrusted"].([]any); !slices.Contains(untrusted, any("cluster_id")) {
		t.Errorf("nodepool-get --json _untrusted %v missing cluster_id", card["_untrusted"])
	}
}

func TestK8sAddons_RussianTable(t *testing.T) {
	russian(t)
	withAddonAPI(t)
	out, errOut, code := execCLI(t, "k8s", "addons")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	t.Logf("\n%s", out)
	assertHas(t, out, []string{
		"ИМЯ           ОТОБРАЖАЕМОЕ ИМЯ  КАТЕГОРИИ       ПЛАТНЫЙ\n",
		"cert-manager  Cert Manager      Безопасность    нет\n",
		"gpu-operator  GPU Operator      AI, Мониторинг  да\n",
		"Показаны 3 из 3. Версии: evo k8s addon-versions <имя>; установка: evo k8s add-addon <id-кластера> <имя>.\n",
	})

	out, _, _ = execCLI(t, "k8s", "addons", "tls")
	assertHas(t, out, []string{"cert-manager", "Показаны 1 из 3."})
	out, _, _ = execCLI(t, "k8s", "addons", "--category", "сети")
	assertHas(t, out, []string{"traefik", "Показаны 1 из 3."})
	out, _, _ = execCLI(t, "k8s", "addons", "--billable")
	assertHas(t, out, []string{"gpu-operator", "Показаны 1 из 3."})

	out, _, code = execCLI(t, "k8s", "addons", "windows")
	if code != 0 {
		t.Fatalf("nothing found: exit %d", code)
	}
	assertHas(t, out, []string{"Плагины не найдены.", "evo k8s addons <подстрока>", "Категории (--category): AI, Безопасность, Мониторинг, Сети."})
}

func TestK8sAddons_JSON(t *testing.T) {
	withAddonAPI(t)
	out, errOut, code := execCLI(t, "--json", "k8s", "addons", "cert")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var got struct {
		Addons []map[string]any `json:"addons"`
		Total  int              `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Total != 3 || len(got.Addons) != 1 {
		t.Fatalf("%v: %s", err, out)
	}
	if dw := got.Addons[0]["deploy_with"].(map[string]any); dw["tool"] != "k8s_add_addon" {
		t.Errorf("row: %v", got.Addons[0])
	}
}

func TestK8sAddonVersions_RussianTable(t *testing.T) {
	russian(t)
	withAddonAPI(t)
	out, errOut, code := execCLI(t, "k8s", "addon-versions", "cert-manager")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	t.Logf("\n%s", out)
	assertHas(t, out, []string{
		"cert-manager — Cert Manager\n",
		"Платный: нет\n",
		"ВЕРСИЯ     ВЕРСИЯ ПЛАГИНА  ПОДДЕРЖКА              KUBERNETES  УЗЛОВ  NAMESPACE     СХЕМА НАСТРОЕК\n",
		"v1.14.0 *  1.1.0           активная               >=1.26.0-0  1      cert-manager  62 Б\n",
		"v1.13.0    1.0.0           поддержка завершается  >=1.25.0-0  —      cert-manager  —\n",
		"* версия, которую add-addon ставит без --version",
	})
	if strings.Contains(out, "Схема настроек v1.14.0") {
		t.Errorf("schema without --full:\n%s", out)
	}
	out, _, _ = execCLI(t, "k8s", "addon-versions", "cert-manager", "--full")
	assertHas(t, out, []string{"Схема настроек v1.14.0:\n{\n  \"type\": \"object\","})

	// Неизвестный плагин — код 4 и подсказка с поиском по каталогу.
	isolateHome(t)
	code, _, errOut = runCLI(t, "", "k8s", "addon-versions", "cert-manger")
	if code != clerrors.ExitNotFound {
		t.Fatalf("unknown addon: exit %d, want 4: %s", code, errOut)
	}
	assertHas(t, errOut, []string{`плагин "cert-manger" не найден`, "evo k8s addons <подстрока>", `Похожие: "cert-manager".`})
}

func TestK8sAddonVersions_BillableMatchesJSON_RUAndEN(t *testing.T) {
	withAddonAPI(t)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, lang := range []struct {
		code  string
		label string
		yes   string
		no    string
	}{
		{i18n.RU, "Платный", "да", "нет"},
		{i18n.EN, "Billable", "yes", "no"},
	} {
		t.Run(lang.code+"/cli", func(t *testing.T) {
			i18n.SetLang(lang.code)
			for _, tc := range []struct {
				addon string
				want  bool
			}{
				{"gpu-operator", true},
				{"cert-manager", false},
			} {
				jsonOut, errOut, code := execCLI(t, "--json", "k8s", "addon-versions", tc.addon)
				if code != 0 {
					t.Fatalf("%s --json exit %d: %s", tc.addon, code, errOut)
				}
				var ans map[string]any
				if err := json.Unmarshal([]byte(jsonOut), &ans); err != nil {
					t.Fatalf("%s invalid json: %v", tc.addon, err)
				}
				gotBillable, ok := ans["billable"].(bool)
				if !ok || gotBillable != tc.want {
					t.Fatalf("%s JSON billable = %v (ok=%v), want %v", tc.addon, ans["billable"], ok, tc.want)
				}
				human, errOut, code := execCLI(t, "k8s", "addon-versions", tc.addon)
				if code != 0 {
					t.Fatalf("%s human exit %d: %s", tc.addon, code, errOut)
				}
				wantLine := lang.label + ": " + lang.no + "\n"
				forbidLine := lang.label + ": " + lang.yes + "\n"
				if gotBillable {
					wantLine, forbidLine = forbidLine, wantLine
				}
				if !strings.Contains(human, wantLine) {
					t.Errorf("%s (%s): missing %q in:\n%s", tc.addon, lang.code, wantLine, human)
				}
				if strings.Contains(human, forbidLine) {
					t.Errorf("%s (%s): unexpected inverted %q in:\n%s", tc.addon, lang.code, forbidLine, human)
				}
			}
		})

		t.Run(lang.code+"/render_all_states", func(t *testing.T) {
			i18n.SetLang(lang.code)
			base := `{"addon":"demo","display_name":"Demo Addon",%s"latest":"v1.0.0","releases":[{"version":"v1.0.0","addon_version":"1.0.0","mode":"ACTIVE","kube_versions":">=1.28","ready_workers":1,"namespace":"demo","has_schema":false,"schema_bytes":0,"latest":true}]}`
			for _, tc := range []struct {
				name   string
				field  string
				want   string
				forbid []string
			}{
				{"true", `"billable":true,`, lang.label + ": " + lang.yes + "\n", []string{lang.label + ": " + lang.no}},
				{"false", `"billable":false,`, lang.label + ": " + lang.no + "\n", []string{lang.label + ": " + lang.yes}},
				{"nil_omitted", "", "", []string{"Платный:", "Billable:"}},
			} {
				raw := strings.Replace(base, "%s", tc.field, 1)
				var buf strings.Builder
				p := output.NewWithWriter(&buf, output.ModePlain, false)
				if err := renderAddonVersions(p, &buf, raw); err != nil {
					t.Fatalf("%s/%s: %v", lang.code, tc.name, err)
				}
				got := buf.String()
				if tc.want != "" && !strings.Contains(got, tc.want) {
					t.Errorf("%s/%s: missing %q in:\n%s", lang.code, tc.name, tc.want, got)
				}
				for _, bad := range tc.forbid {
					if strings.Contains(got, bad) {
						t.Errorf("%s/%s: unexpected %q in:\n%s", lang.code, tc.name, bad, got)
					}
				}
			}
		})
	}
}

func TestK8sAddAddon_ConfirmationAndConfigFile(t *testing.T) {
	russian(t)
	api := withAddonAPI(t)

	_, errOut, code := execCLI(t, "k8s", "add-addon", addonClusterID, "cert-manager")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("exit %d, want 3: %s", code, errOut)
	}
	t.Logf("\n%s", errOut)
	assertHas(t, errOut, []string{
		"Будет установлено: плагин cert-manager в кластер",
		"кластер:    k8s-dev (" + addonClusterID + ")",
		"версия:     v1.14.0",
		"пространство имён: cert-manager",
		"нужен Kubernetes: >=1.26.0-0",
		"Kubernetes кластера: v1.31.4",
		"узлов в группах: 2",
		"платный плагин: нет",
		"не проверено: установлен ли плагин уже",
	})
	assertNoJargon(t, errOut)

	if out, errOut, code := execCLI(t, "k8s", "add-addon", addonClusterID, "cert-manager", "--dry-run"); code != 0 || !strings.Contains(out+errOut, "версия:     v1.14.0") {
		t.Errorf("--dry-run: exit %d %s%s", code, out, errOut)
	}
	if len(api.posts) != 0 {
		t.Fatalf("installed without consent: %v", api.posts)
	}

	dir := t.TempDir()
	cfg := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(cfg, []byte(`{"replicas": 2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := execCLI(t, "--yes", "k8s", "add-addon", addonClusterID, "cert-manager", "--version", "v1.13.0", "--config", cfg)
	if code != 0 {
		t.Fatalf("--yes: exit %d: %s", code, errOut)
	}
	if len(api.posts) != 1 || !strings.Contains(api.posts[0], `"addonConfiguration":"{\"replicas\":2}"`) || !strings.Contains(api.posts[0], `"appVersion":"v1.13.0"`) {
		t.Errorf("posted: %v", api.posts)
	}
	assertHas(t, out, []string{"installing", "op-7"})

	// "-" — настройки из stdin.
	isolateHome(t)
	if code, _, errOut := runCLI(t, `{"replicas": 3}`, "--yes", "k8s", "add-addon", addonClusterID, "cert-manager", "--config", "-"); code != 0 {
		t.Fatalf("--config -: exit %d: %s", code, errOut)
	}
	if len(api.posts) != 2 || !strings.Contains(api.posts[1], `"addonConfiguration":"{\"replicas\":3}"`) {
		t.Errorf("--config -: %v", api.posts)
	}

	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte(`[1, 2]`), 0o600)
	for _, f := range []string{bad, filepath.Join(dir, "missing.json")} {
		if _, errOut, code := execCLI(t, "--yes", "k8s", "add-addon", addonClusterID, "cert-manager", "--config", f); code != clerrors.ExitGeneral || !strings.Contains(errOut, "--config") {
			t.Errorf("--config %s: exit %d %s", f, code, errOut)
		}
	}
	if len(api.posts) != 2 {
		t.Errorf("a bad --config reached the API: %v", api.posts)
	}
}

// isolateHome keeps runCLI (the real run, stderr with hints) away from the
// profiles of the machine running the tests.
func isolateHome(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
}
