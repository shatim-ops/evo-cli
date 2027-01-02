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
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// Дерево k8s: addons, addon-versions, add-addon на поддельном mk8s (формы
// каталога — как у живого API, api-probe #5). Все UUID выдуманы.

const addonClusterID = "00000000-0000-0000-0000-0000000000e1"

// The list and get endpoints return the same node pool; the tools project
// a summary or a detailed card from it.
const addonNodePool = `{"id":"` + parityVM + `","clusterId":"` + addonClusterID + `","name":"pool-1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING",
			"scalePolicy":{"fixedScale":{"count":2}},"machineConfiguration":{"flavor":{"name":"k8s-2-4","cpu":2,"ram":4},"disk":{"size":20,"typeName":"SSD"}},
			"networkConfiguration":{"nodesSubnetId":"00000000-0000-4000-8000-0000000005b1","securityGroupId":"00000000-0000-4000-8000-0000000005c1"},"autoRepair":{"enabled":true},
			"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`

// addonAPI отвечает вместо mk8s.api.cloud.ru и запоминает запросы и тела POST.
type addonAPI struct {
	mu             sync.Mutex
	reqs           []string
	posts          []string
	clusterVersion string
	poolVersion    string
	addonsJSON     string
	releasesBy     map[string]string
	createResp     string
}

func (a *addonAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reqs = append(a.reqs, r.Method+" "+r.URL.Path)
	switch {
	case r.URL.Host != "mk8s.api.cloud.ru" || r.URL.Query().Get("projectId") == "" && r.URL.Query().Get("project_id") == "":
		http.Error(w, `{"message":"unexpected"}`, 400)
	case r.URL.Path == "/v3/addons":
		if a.addonsJSON != "" {
			_, _ = io.WriteString(w, a.addonsJSON)
		} else {
			_, _ = io.WriteString(w, `{"addons":[
			{"name":"cert-manager","displayName":"Cert Manager","description":"TLS-сертификаты","categories":["Безопасность"],"isBillable":false},
			{"name":"traefik","displayName":"Traefik Ingress","categories":["Сети"],"isBillable":false},
			{"name":"gpu-operator","displayName":"GPU Operator","categories":["AI","Мониторинг"],"isBillable":true}]}`)
		}
	case strings.HasPrefix(r.URL.Path, "/v3/addons/") && a.releasesBy != nil && a.releasesBy[strings.TrimPrefix(r.URL.Path, "/v3/addons/")] != "":
		_, _ = io.WriteString(w, a.releasesBy[strings.TrimPrefix(r.URL.Path, "/v3/addons/")])
	case r.URL.Path == "/v3/addons/cert-manager":
		_, _ = io.WriteString(w, `{"releases":[
			{"addonVersion":"1.0.0","appVersion":"v1.13.0","addonNamespace":"cert-manager","mode":"SUPPORT_MODE_END_OF_SUPPORT","requirements":{"kubeVersions":">=1.25.0-0"}},
			{"addonVersion":"1.1.0","appVersion":"v1.14.0","addonNamespace":"cert-manager","configurationSchema":"{\"type\":\"object\",\"properties\":{\"replicas\":{\"type\":\"integer\"}}}","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}]}`)
	case r.URL.Path == "/v3/addons/gpu-operator":
		_, _ = io.WriteString(w, `{"releases":[
			{"addonVersion":"2.0.0","appVersion":"v24.3.0","addonNamespace":"gpu-operator","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}]}`)
	case r.URL.Path == "/v3/clusters" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"clusters":[]}`)
	case r.URL.Path == "/v3/clusters/"+addonClusterID+":upgrade" && r.Method == http.MethodPost:
		b, _ := io.ReadAll(r.Body)
		a.posts = append(a.posts, string(b))
		var body struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &body) == nil && body.Version != "" {
			a.clusterVersion = body.Version
		}
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","resourceId":"`+addonClusterID+`","done":false}`)
	case r.URL.Path == "/v3/clusters/"+addonClusterID:
		ver := a.clusterVersion
		if ver == "" {
			ver = "v1.31.4"
		}
		_, _ = io.WriteString(w, `{"id":"`+addonClusterID+`","name":"k8s-dev","status":"OBJECT_STATUS_RUNNING","version":"`+ver+`","projectId":"`+pvProject+`","controlPlane":{"version":"`+ver+`"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`)
	case r.URL.Path == "/v3/clusters/"+parityVM:
		// The cluster the operation of the parity world is of (jsonOp):
		// k8s_operation reads it for resource_status.
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","name":"k8s-dev","version":"v1.31.4","status":"RUNNING","projectId":"`+pvProject+`"}`)
	case r.URL.Path == "/v3/nodePools/"+parityVM+":upgrade" && r.Method == http.MethodPost:
		b, _ := io.ReadAll(r.Body)
		a.posts = append(a.posts, string(b))
		var body struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &body) == nil && body.Version != "" {
			a.poolVersion = body.Version
		}
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","resourceId":"`+parityVM+`","done":false}`)
	case r.URL.Path == "/v3/nodePools/"+parityVM && (r.Method == http.MethodPatch || r.Method == http.MethodDelete):
		// The scale and the delete of the pool below: its operation.
		_, _ = io.WriteString(w, `{"id":"`+parityVM+`","resourceId":"`+parityVM+`","done":false}`)
	case r.URL.Path == "/v3/nodePools/"+parityVM:
		// The node pool k8s_nodepool_get reads.
		np := addonNodePool
		if a.poolVersion != "" {
			np = strings.Replace(np, `"version":"v1.31.4"`, `"version":"`+a.poolVersion+`"`, 1)
		}
		_, _ = io.WriteString(w, np)
	case r.URL.Path == "/v3/nodePools" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"nodePools":[`+addonNodePool+`]}`)
	case r.URL.Path == "/v3/clusterAddons" && r.Method == http.MethodGet:
		http.Error(w, `{"message":"bad request"}`, 400)
	case r.URL.Path == "/v3/clusterAddons" && r.Method == http.MethodPost:
		b, _ := io.ReadAll(r.Body)
		a.posts = append(a.posts, string(b))
		if a.createResp != "" {
			_, _ = io.WriteString(w, a.createResp)
		} else {
			_, _ = io.WriteString(w, `{"id":"op-7","resourceId":"ca-7","done":false}`)
		}
	default:
		http.Error(w, `{"message":"not found"}`, 404)
	}
	return w.Result(), nil
}

func withAddonAPI(t *testing.T) *addonAPI {
	t.Helper()
	t.Chdir(t.TempDir())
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

func TestK8sAddonVersions_IsBillableThreeStates_EndToEnd(t *testing.T) {
	api := withAddonAPI(t)
	api.addonsJSON = `{"addons":[
		{"name":"unknown-addon","displayName":"Unknown Addon","categories":["Сети"]},
		{"name":"free-addon","displayName":"Free Addon","categories":["Сети"],"isBillable":false},
		{"name":"paid-addon","displayName":"Paid Addon","categories":["Сети"],"isBillable":true}
	]}`
	relBody := `{"releases":[{"addonVersion":"1.0.0","appVersion":"v1.0.0","addonNamespace":"demo","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.28.0-0","readyWorkers":1}}]}`
	api.releasesBy = map[string]string{
		"unknown-addon": relBody,
		"free-addon":    relBody,
		"paid-addon":    relBody,
	}

	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	srv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		return toolEngine(o)
	}, "test")
	declareStateDir(srv)

	cases := []struct {
		addon      string
		wantSet    bool
		wantBool   bool
		wantRU     string
		wantEN     string
		forbidRU   []string
		forbidEN   []string
		listCellRU string
		listCellEN string
	}{
		{
			addon:      "unknown-addon",
			wantSet:    false,
			forbidRU:   []string{"Платный:", "Billable:"},
			forbidEN:   []string{"Платный:", "Billable:"},
			listCellRU: "—",
			listCellEN: "—",
		},
		{
			addon:      "free-addon",
			wantSet:    true,
			wantBool:   false,
			wantRU:     "Платный: нет\n",
			wantEN:     "Billable: no\n",
			forbidRU:   []string{"Платный: да"},
			forbidEN:   []string{"Billable: yes"},
			listCellRU: "нет",
			listCellEN: "no",
		},
		{
			addon:      "paid-addon",
			wantSet:    true,
			wantBool:   true,
			wantRU:     "Платный: да\n",
			wantEN:     "Billable: yes\n",
			forbidRU:   []string{"Платный: нет"},
			forbidEN:   []string{"Billable: no"},
			listCellRU: "да",
			listCellEN: "yes",
		},
	}

	assertJSONBillable := func(t *testing.T, surface, addon string, raw string, wantSet, wantBool bool) {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("%s %s invalid JSON: %v (%s)", surface, addon, err, raw)
		}
		got, exists := obj["billable"]
		if exists != wantSet {
			t.Fatalf("%s %s: billable exists=%v (%v), want %v; body=%s", surface, addon, exists, got, wantSet, raw)
		}
		if wantSet {
			if b, ok := got.(bool); !ok || b != wantBool {
				t.Fatalf("%s %s: billable=%v, want %v; body=%s", surface, addon, got, wantBool, raw)
			}
		}
	}

	for _, tc := range cases {
		t.Run("addon_versions/"+tc.addon, func(t *testing.T) {
			// CLI --json
			jsonOut, errOut, code := execCLI(t, "--json", "k8s", "addon-versions", tc.addon)
			if code != 0 {
				t.Fatalf("cli --json exit %d: %s", code, errOut)
			}
			assertJSONBillable(t, "cli --json", tc.addon, jsonOut, tc.wantSet, tc.wantBool)

			// MCP tools/call
			ans, _ := roDecode(t, runStdio(t, srv, roRequest("tools/call", map[string]any{
				"name":      "k8s_addon_versions",
				"arguments": map[string]any{"name": tc.addon},
			})))
			if ans.rpcErr != "" || ans.isErr {
				t.Fatalf("mcp k8s_addon_versions %s failed: rpcErr=%q text=%s", tc.addon, ans.rpcErr, ans.text)
			}
			assertJSONBillable(t, "mcp tools/call", tc.addon, ans.text, tc.wantSet, tc.wantBool)

			// CLI RU
			i18n.SetLang(i18n.RU)
			ruOut, errOut, code := execCLI(t, "k8s", "addon-versions", tc.addon)
			if code != 0 {
				t.Fatalf("cli RU exit %d: %s", code, errOut)
			}
			if tc.wantRU != "" && !strings.Contains(ruOut, tc.wantRU) {
				t.Errorf("cli RU %s: missing %q in:\n%s", tc.addon, tc.wantRU, ruOut)
			}
			for _, bad := range tc.forbidRU {
				if strings.Contains(ruOut, bad) {
					t.Errorf("cli RU %s: unexpected %q in:\n%s", tc.addon, bad, ruOut)
				}
			}

			// CLI EN
			i18n.SetLang(i18n.EN)
			enOut, errOut, code := execCLI(t, "k8s", "addon-versions", tc.addon)
			if code != 0 {
				t.Fatalf("cli EN exit %d: %s", code, errOut)
			}
			if tc.wantEN != "" && !strings.Contains(enOut, tc.wantEN) {
				t.Errorf("cli EN %s: missing %q in:\n%s", tc.addon, tc.wantEN, enOut)
			}
			for _, bad := range tc.forbidEN {
				if strings.Contains(enOut, bad) {
					t.Errorf("cli EN %s: unexpected %q in:\n%s", tc.addon, bad, enOut)
				}
			}
		})
	}

	t.Run("addons_list", func(t *testing.T) {
		checkListJSON := func(surface, raw string) {
			t.Helper()
			var list struct {
				Addons []map[string]any `json:"addons"`
			}
			if err := json.Unmarshal([]byte(raw), &list); err != nil {
				t.Fatalf("%s invalid json: %v (%s)", surface, err, raw)
			}
			byName := map[string]map[string]any{}
			for _, row := range list.Addons {
				byName[row["name"].(string)] = row
			}
			for _, tc := range cases {
				row, ok := byName[tc.addon]
				if !ok {
					t.Fatalf("%s missing addon %s", surface, tc.addon)
				}
				got, exists := row["billable"]
				if exists != tc.wantSet {
					t.Errorf("%s %s: billable exists=%v (%v), want %v", surface, tc.addon, exists, got, tc.wantSet)
				} else if tc.wantSet && got != tc.wantBool {
					t.Errorf("%s %s: billable=%v, want %v", surface, tc.addon, got, tc.wantBool)
				}
			}
		}

		// CLI --json
		jsonOut, errOut, code := execCLI(t, "--json", "k8s", "addons")
		if code != 0 {
			t.Fatalf("cli --json k8s addons exit %d: %s", code, errOut)
		}
		checkListJSON("cli --json k8s addons", jsonOut)

		// MCP tools/call
		ans, _ := roDecode(t, runStdio(t, srv, roRequest("tools/call", map[string]any{
			"name":      "k8s_addons",
			"arguments": map[string]any{},
		})))
		if ans.rpcErr != "" || ans.isErr {
			t.Fatalf("mcp k8s_addons failed: rpcErr=%q text=%s", ans.rpcErr, ans.text)
		}
		checkListJSON("mcp k8s_addons", ans.text)

		// CLI RU table
		i18n.SetLang(i18n.RU)
		ruOut, errOut, code := execCLI(t, "k8s", "addons")
		if code != 0 {
			t.Fatalf("cli RU k8s addons exit %d: %s", code, errOut)
		}
		for _, tc := range cases {
			found := false
			for line := range strings.SplitSeq(ruOut, "\n") {
				if strings.HasPrefix(line, tc.addon+" ") {
					found = true
					fields := strings.Fields(line)
					if got := fields[len(fields)-1]; got != tc.listCellRU {
						t.Errorf("cli RU k8s addons %s: billable cell %q, want %q (line: %q)", tc.addon, got, tc.listCellRU, line)
					}
				}
			}
			if !found {
				t.Errorf("cli RU k8s addons missing row for %s:\n%s", tc.addon, ruOut)
			}
		}

		// CLI EN table
		i18n.SetLang(i18n.EN)
		enOut, errOut, code := execCLI(t, "k8s", "addons")
		if code != 0 {
			t.Fatalf("cli EN k8s addons exit %d: %s", code, errOut)
		}
		for _, tc := range cases {
			found := false
			for line := range strings.SplitSeq(enOut, "\n") {
				if strings.HasPrefix(line, tc.addon+" ") {
					found = true
					fields := strings.Fields(line)
					if got := fields[len(fields)-1]; got != tc.listCellEN {
						t.Errorf("cli EN k8s addons %s: billable cell %q, want %q (line: %q)", tc.addon, got, tc.listCellEN, line)
					}
				}
			}
			if !found {
				t.Errorf("cli EN k8s addons missing row for %s:\n%s", tc.addon, enOut)
			}
		}
	})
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

func TestK8sAddAddon_ConfigRefusal(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })
	const marker = "SYNTHETIC-SECRET-MARKER-ADDON-9991"
	// The decoder can quote an entire out-of-range number, or one bad byte.
	const number = "27183650904512e999"
	for _, lang := range []string{i18n.RU, i18n.EN} {
		i18n.SetLang(lang)
		for _, tc := range []struct{ name, config, en, ru string }{
			{"null", "null", "not an object", "не объект"},
			{"array", "[1,2]", "at byte 1", "байт 1"},
			{"string", `"` + marker + `"`, "at byte ", "байт "},
			{"syntax", "{" + marker, "not valid JSON (at byte 2)", "не JSON (байт 2)"},
			{"overflow", `{"` + marker + `":` + number + `}`, "number out of range", "число вне диапазона"},
		} {
			t.Run(lang+"/"+tc.name, func(t *testing.T) {
				isolateHome(t)
				api := withAddonAPI(t)
				check := func(source, raw string) {
					t.Helper()
					for _, leak := range []string{marker, number, tc.config, "'S'"} {
						if strings.Contains(raw, leak) {
							t.Errorf("%s repeats config data: %s", source, raw)
						}
					}
				}
				want := i18n.T(tc.en, tc.ru)
				// Keep config a string through the outer JSON decoder.
				args := map[string]any{"cluster_id": addonClusterID, "name": "cert-manager", "config": tc.config}
				data, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				argv := []string{"tools", "call", "k8s_add_addon", "--args-json", string(data)}
				code, out, stderr := runCLI(t, "", argv...)
				check("CLI", out+stderr)
				result := decodeObject(t, out)
				if code != clerrors.ExitGeneral || result["reason"] != clerrors.CodeUsage || !strings.Contains(stderr, want) {
					t.Errorf("CLI exit %d: %s%s", code, out, stderr)
				}

				code, out, stderr = runCLI(t, "", append([]string{"--json"}, argv...)...)
				check("CLI --json", out+stderr)
				env, ok := errorEnvelope(stderr)
				if code != clerrors.ExitGeneral || !ok || env.Reason != clerrors.CodeUsage || !strings.Contains(env.Message, tc.en) {
					t.Errorf("CLI --json exit %d: %s%s", code, out, stderr)
				}

				srv := mcp.New(toolEngine, "test")
				declareStateDir(srv)
				raw := runStdio(t, srv, roRequest("tools/call", map[string]any{"name": "k8s_add_addon", "arguments": args}))
				check("MCP", string(raw))
				ans, _ := roDecode(t, raw)
				doc := decodeObject(t, ans.text)
				msg, _ := doc["error"].(string)
				if !ans.isErr || doc["reason"] != clerrors.CodeUsage || !strings.Contains(msg, want) {
					t.Errorf("MCP: %s", raw)
				}
				if len(api.reqs) != 0 {
					t.Errorf("bad config reached the API: %v", api.reqs)
				}
			})
		}
	}
}

func TestK8sAddAddon_ResolveModeNormalization(t *testing.T) {
	prev := i18n.Lang()
	i18n.SetLang(i18n.EN)
	t.Cleanup(func() { i18n.SetLang(prev) })
	api := withAddonAPI(t)

	for _, bad := range []string{"BAD", "bogus", "merge", "PRESERVE", "   "} {
		_, errOut, code := execCLI(t, "k8s", "add-addon", addonClusterID, "cert-manager", "--resolve-mode", bad)
		if code != clerrors.ExitGeneral || !strings.Contains(errOut, "USAGE: resolve_mode: the value is not one of NONE, OVERWRITE") {
			t.Errorf("--resolve-mode %q: exit %d, want 1 USAGE with enum error:\n%s", bad, code, errOut)
		}
	}
	for _, argv := range [][]string{
		{"--json", "k8s", "add-addon", addonClusterID, "cert-manager", "--resolve-mode", "BAD"},
		{"tools", "call", "k8s_add_addon", "--arg", "cluster_id=" + addonClusterID, "--arg", "name=cert-manager", "--arg", "resolve_mode=BAD"},
	} {
		_, errOut, code := execCLI(t, argv...)
		if code != clerrors.ExitGeneral || !strings.Contains(errOut, "USAGE") || !strings.Contains(errOut, "resolve_mode: the value is not one of NONE, OVERWRITE") {
			t.Errorf("%v: exit %d, want 1 USAGE with enum error:\n%s", argv, code, errOut)
		}
	}
	i18n.SetLang(i18n.RU)
	_, errOutRU, codeRU := execCLI(t, "k8s", "add-addon", addonClusterID, "cert-manager", "--resolve-mode", "BAD")
	if codeRU != clerrors.ExitGeneral || !strings.Contains(errOutRU, "USAGE") {
		t.Errorf("RU --resolve-mode BAD: exit %d, want 1 USAGE:\n%s", codeRU, errOutRU)
	}
	i18n.SetLang(i18n.EN)
	if len(api.reqs) != 0 {
		t.Fatalf("invalid --resolve-mode reached the API: %v", api.reqs)
	}

	// Omitting --resolve-mode defaults to RESOLVE_CONFLICTS_MODE_NONE.
	outDefault, errDefault, codeDefault := execCLI(t, "--json", "k8s", "add-addon", addonClusterID, "cert-manager", "--dry-run")
	if codeDefault != 0 || !strings.Contains(outDefault+errDefault, `"RESOLVE_CONFLICTS_MODE_NONE"`) {
		t.Errorf("omitted --resolve-mode --dry-run: exit %d, want 0 with RESOLVE_CONFLICTS_MODE_NONE:\nout=%s\nerr=%s", codeDefault, outDefault, errDefault)
	}

	// Compatible normalization (case folding, surrounding spaces, empty -> NONE),
	// with exact API enum value in both preview and confirmed POST.
	for _, tc := range []struct {
		mode    string
		wantAPI string
	}{
		{"", "RESOLVE_CONFLICTS_MODE_NONE"},
		{"NONE", "RESOLVE_CONFLICTS_MODE_NONE"},
		{"None", "RESOLVE_CONFLICTS_MODE_NONE"},
		{" NONE", "RESOLVE_CONFLICTS_MODE_NONE"},
		{"OVERWRITE", "RESOLVE_CONFLICTS_MODE_OVERWRITE"},
		{"overwrite", "RESOLVE_CONFLICTS_MODE_OVERWRITE"},
		{" OVERWRITE", "RESOLVE_CONFLICTS_MODE_OVERWRITE"},
		{"OVERWRITE ", "RESOLVE_CONFLICTS_MODE_OVERWRITE"},
	} {
		out, errOut, code := execCLI(t, "--json", "k8s", "add-addon", addonClusterID, "cert-manager", "--resolve-mode", tc.mode, "--dry-run")
		if code != 0 || !strings.Contains(out+errOut, `"`+tc.wantAPI+`"`) {
			t.Errorf("--resolve-mode %q --dry-run: exit %d, want 0 with %s:\nout=%s\nerr=%s", tc.mode, code, tc.wantAPI, out, errOut)
		}
		postsBefore := len(api.posts)
		_, errOut, code = execCLI(t, "--yes", "k8s", "add-addon", addonClusterID, "cert-manager", "--resolve-mode", tc.mode)
		if code != 0 {
			t.Fatalf("--resolve-mode %q --yes: exit %d: %s", tc.mode, code, errOut)
		}
		if len(api.posts) != postsBefore+1 || !strings.Contains(api.posts[postsBefore], `"resolveMode":"`+tc.wantAPI+`"`) {
			t.Errorf("--resolve-mode %q POST: want resolveMode=%s, got %v", tc.mode, tc.wantAPI, api.posts[postsBefore:])
		}
	}
}

// Catalogue appVersion containing control characters or ANSI escapes must be
// escaped consistently across native k8s add-addon, tools call k8s_add_addon,
// JSON details.message, and MCP message, with "message" listed in _untrusted.
func TestK8sAddAddon_AppVersionEscapedAndUntrusted(t *testing.T) {
	const hostileVer = "1.2.3\nSample\x1b[31m"
	escapedVer := engine.PreviewText(hostileVer)

	api := withAddonAPI(t)
	api.releasesBy = map[string]string{
		"cert-manager": `{"releases":[` +
			`{"addonVersion":"1.2.3","appVersion":"1.2.3\nSample\u001b[31m","addonNamespace":"","mode":"SUPPORT_MODE_ACTIVE","requirements":{"kubeVersions":">=1.26.0-0","readyWorkers":1}}` +
			`]}`,
	}

	assertCleanPreview := func(t *testing.T, label, text string) {
		t.Helper()
		if strings.Contains(text, "\x1b") {
			t.Errorf("%s contains raw ESC:\n%q", label, text)
		}
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "Sample") {
				t.Errorf("%s broke line on raw newline from appVersion: %q", label, line)
			}
		}
		if !strings.Contains(text, escapedVer) {
			t.Errorf("%s missing escaped appVersion %s:\n%s", label, escapedVer, text)
		}
	}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			prev := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			// 1. Native k8s add-addon (--dry-run and unconfirmed).
			out, errOut, code := execCLI(t, "k8s", "add-addon", addonClusterID, "cert-manager", "--dry-run")
			if code != 0 {
				t.Fatalf("k8s add-addon --dry-run exit %d: %s%s", code, out, errOut)
			}
			assertCleanPreview(t, "native --dry-run "+lang, out+errOut)

			code, out, errOut = runCLI(t, "", "k8s", "add-addon", addonClusterID, "cert-manager")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("k8s add-addon unconfirmed exit %d, want 3: %s%s", code, out, errOut)
			}
			assertCleanPreview(t, "native unconfirmed "+lang, errOut)

			// 2. tools call k8s_add_addon (--dry-run and unconfirmed).
			out, errOut, code = execCLI(t, "tools", "call", "k8s_add_addon",
				"--arg", "cluster_id="+addonClusterID, "--arg", "name=cert-manager", "--dry-run")
			if code != 0 {
				t.Fatalf("tools call --dry-run exit %d: %s%s", code, out, errOut)
			}
			assertCleanPreview(t, "tools call --dry-run "+lang, out+errOut)

			code, out, errOut = runCLI(t, "", "tools", "call", "k8s_add_addon",
				"--arg", "cluster_id="+addonClusterID, "--arg", "name=cert-manager")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("tools call unconfirmed exit %d, want 3: %s%s", code, out, errOut)
			}
			assertCleanPreview(t, "tools call unconfirmed "+lang, errOut)

			// 3. tools call --dry-run --json: preview.details.message escaped and _untrusted has "message".
			out, errOut, code = execCLI(t, "--json", "tools", "call", "k8s_add_addon",
				"--arg", "cluster_id="+addonClusterID, "--arg", "name=cert-manager", "--dry-run")
			if code != 0 {
				t.Fatalf("tools call --dry-run --json exit %d: %s%s", code, out, errOut)
			}
			var dryDoc struct {
				Preview struct {
					Details map[string]any `json:"details"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(out), &dryDoc); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, out)
			}
			msg, _ := dryDoc.Preview.Details["message"].(string)
			assertCleanPreview(t, "tools call --json details.message "+lang, msg)
			untrusted, _ := dryDoc.Preview.Details["_untrusted"].([]any)
			if !slices.Contains(untrusted, any("message")) {
				t.Errorf("tools call --json details._untrusted = %v, want to include \"message\"", untrusted)
			}

			// 4. MCP stdio k8s_add_addon: message escaped and _untrusted has "message" and "preview".
			srv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
				if o == nil {
					o = map[string]any{}
				}
				return toolEngine(o)
			}, "test")
			declareStateDir(srv)
			ans, _ := roDecode(t, runStdio(t, srv, roRequest("tools/call", map[string]any{
				"name": "k8s_add_addon",
				"arguments": map[string]any{
					"cluster_id": addonClusterID,
					"name":       "cert-manager",
				},
			})))
			if ans.rpcErr != "" || !ans.isErr {
				t.Fatalf("MCP k8s_add_addon preview expected isErr=true, got rpcErr=%q isErr=%v text=%s", ans.rpcErr, ans.isErr, ans.text)
			}
			var mcpDoc map[string]any
			if err := json.Unmarshal([]byte(ans.text), &mcpDoc); err != nil {
				t.Fatalf("invalid MCP JSON: %v\n%s", err, ans.text)
			}
			mcpMsg, _ := mcpDoc["message"].(string)
			assertCleanPreview(t, "MCP message "+lang, mcpMsg)
			mcpUntrusted, _ := mcpDoc["_untrusted"].([]any)
			if !slices.Contains(mcpUntrusted, any("message")) || !slices.Contains(mcpUntrusted, any("preview")) {
				t.Errorf("MCP _untrusted = %v, want \"message\" and \"preview\"", mcpUntrusted)
			}
		})
	}
}

func TestK8sAddAddon_FailedOperation_CLIAndJSON_RUEN(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const bearerCanary = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.cli-secret-canary"
	payload := `{"id":"op-9","done":true,"error":{"code":9,"message":"install rejected Bearer ` + bearerCanary + `"}}`

	for _, tc := range []struct {
		name       string
		lang       string
		asJSON     bool
		wantMsg    string
		wantRedact string
	}{
		{name: "en_text", lang: i18n.EN, wantMsg: `mk8s operation "op-9" failed:`, wantRedact: "Bearer [REDACTED]"},
		{name: "ru_text", lang: i18n.RU, wantMsg: `операция mk8s "op-9" завершилась ошибкой:`, wantRedact: "Bearer [REDACTED]"},
		{name: "json", lang: i18n.RU, asJSON: true, wantMsg: `mk8s operation "op-9" failed:`, wantRedact: "Bearer [REDACTED]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHome(t)
			api := withAddonAPI(t)
			api.createResp = payload
			i18n.SetLang(tc.lang)

			args := []string{"--yes"}
			if tc.asJSON {
				args = append(args, "--json")
			}
			args = append(args, "k8s", "add-addon", addonClusterID, "cert-manager")
			code, stdout, stderr := runCLI(t, "", args...)
			if code != clerrors.ExitGeneral {
				t.Fatalf("exit code = %d, want %d (USAGE)\nstdout=%s\nstderr=%s", code, clerrors.ExitGeneral, stdout, stderr)
			}
			combined := stdout + "\n" + stderr
			for _, leak := range []string{bearerCanary, `{"code":9`} {
				if strings.Contains(combined, leak) {
					t.Errorf("CLI output leaked %q:\n%s", leak, combined)
				}
			}
			if !strings.Contains(combined, tc.wantRedact) {
				t.Errorf("expected %q in CLI output:\n%s", tc.wantRedact, combined)
			}
			if tc.asJSON {
				var env struct {
					Error struct {
						Code    int            `json:"code"`
						Reason  string         `json:"reason"`
						Message string         `json:"message"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				}
				lines := strings.Split(strings.TrimSpace(stderr), "\n")
				last := strings.TrimSpace(lines[len(lines)-1])
				if err := json.Unmarshal([]byte(last), &env); err != nil {
					t.Fatalf("invalid JSON error %q: %v", last, err)
				}
				if env.Error.Code != clerrors.ExitGeneral || env.Error.Reason != clerrors.CodeUsage {
					t.Errorf("error = %+v, want code=%d reason=%s", env.Error, clerrors.ExitGeneral, clerrors.CodeUsage)
				}
				if env.Error.Details["operation_id"] != "op-9" {
					t.Errorf("details.operation_id = %v, want op-9 (raw=%s)", env.Error.Details["operation_id"], stderr)
				}
				if !strings.Contains(env.Error.Message, tc.wantMsg) {
					t.Errorf("error.message = %q, want substring %q", env.Error.Message, tc.wantMsg)
				}
				return
			}
			if !strings.Contains(combined, tc.wantMsg) {
				t.Errorf("text output missing %q:\n%s", tc.wantMsg, combined)
			}
		})
	}
}

// isolateHome keeps runCLI (the real run, stderr with hints) away from the
// profiles of the machine running the tests.
func isolateHome(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
}
