// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
)

// evo marketplace list: поддельный каталог образов (imageCloud) и mk8s
// (addonAPI) сразу. Все UUID выдуманы.

func withMarketplace(t *testing.T, mk8s http.RoundTripper) imageCloud {
	t.Helper()
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	t.Setenv("CLOUDRU_REGION", "")
	cloud := newImageCloud()
	oldRT := httpretry.DefaultBase
	httpretry.DefaultBase = mk8s
	old := toolEngine
	stoppedClock(t)
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := buildEngine(o)
		if err != nil {
			return nil, err
		}
		e.Auth, e.Cloud = previewToken{}, cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine, httpretry.DefaultBase = old, oldRT })
	return cloud
}

// mk8sDown отвечает 500 на всё.
type mk8sDown struct{}

func (mk8sDown) RoundTrip(*http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	http.Error(w, `{"message":"internal"}`, 500)
	return w.Result(), nil
}

func TestMarketplaceList_RussianTable(t *testing.T) {
	russian(t)
	cloud := withMarketplace(t, &addonAPI{})
	cloud.hidden[imgID(1)] = true
	out, errOut, code := execCLI(t, "marketplace", "list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	t.Logf("\n%s", out)
	assertHas(t, out, []string{
		"ВИД        ИМЯ                   ОТОБРАЖАЕМОЕ ИМЯ                ДОСТУПЕН ПРОЕКТУ  ПЛАТНЫЙ  КАК РАЗВЕРНУТЬ\n",
		"vm-os      alse-base-1-7-7       Astra Linux SE «Базовый» 1.7.7  да                —        evo vm create <имя-вм> --image alse-base-1-7-7\n",
		"vm-os      Ubuntu-24.04          Ubuntu 24.04                    да                —        evo vm create <имя-вм> --image Ubuntu-24.04\n",
		"vm-app     OpensearchDashboards  OpenSearch Dashboards           да                —        evo vm create <имя-вм> --image OpensearchDashboards\n",
		"k8s-addon  cert-manager          Cert Manager                    —                 нет      evo k8s add-addon <id-кластера> cert-manager\n",
		"Показаны 6 из 8: vm-os — 2, vm-app — 1, k8s-addon — 3.\n",
		"Скрыты образы: недоступны проекту: 1; не готовы ни в одной зоне: 1; показать — --all.\n",
		"Недоступные проекту образы есть в каталоге Cloud.ru",
		"(эвристика)",
		"в расчёте цены любой образ стоит 0",
	})
	// Порядок: по виду, затем по отображаемому имени.
	order := []string{"alse-base-1-7-7 ", "Ubuntu-24.04 ", "OpensearchDashboards ", "cert-manager ", "gpu-operator ", "traefik "}
	last := -1
	for _, name := range order {
		i := strings.Index(out, name)
		if i < last {
			t.Errorf("%q out of order:\n%s", name, out)
		}
		last = i
	}
	if strings.Contains(out, "AstraLinuxSmolensk1.8.3KES") || strings.Contains(out, "astra-voronej") {
		t.Errorf("hidden images shown:\n%s", out)
	}

	// --all: скрытые — с пометкой вместо команды.
	out, _, _ = execCLI(t, "marketplace", "list", "astra", "--all")
	t.Logf("\n%s", out)
	assertHas(t, out, []string{
		"vm-os  AstraLinuxSmolensk1.8.3KES  Astra Linux Смоленск 1.8.3 KES  НЕТ               недоступен проекту\n",
		"vm-os  astra-voronej               astra-voronej-cc11079           да                не готов ни в одной зоне\n",
		"Показаны 3 из 3: vm-os — 3, vm-app — 0, k8s-addon — 0.",
	})

	out, _, _ = execCLI(t, "marketplace", "list", "--kind", "k8s-addon", "tls")
	assertHas(t, out, []string{"cert-manager", "Показаны 1 из 1: vm-os — 0, vm-app — 0, k8s-addon — 1."})
	if strings.Contains(out, "эвристика") {
		t.Errorf("image note without images:\n%s", out)
	}

	out, _, code = execCLI(t, "marketplace", "list", "no-such-thing")
	if code != 0 {
		t.Fatalf("nothing found: exit %d", code)
	}
	assertHas(t, out, []string{"Ничего не найдено.", "evo marketplace list <подстрока>"})

	if _, errOut, code := execCLI(t, "marketplace", "list", "--kind", "vm"); code != clerrors.ExitGeneral || !strings.Contains(errOut, "kind") {
		t.Errorf("bad --kind: exit %d %s", code, errOut)
	}
}

// Каталог плагинов недоступен: образы показаны, предупреждение в stderr,
// код 0. --json — ответ инструмента.
func TestMarketplaceList_AddonsDownAndJSON(t *testing.T) {
	russian(t)
	withMarketplace(t, mk8sDown{})
	out, errOut, code := execCLI(t, "marketplace", "list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	assertHas(t, out, []string{"Ubuntu-24.04", "k8s-addon — 0."})
	assertHas(t, errOut, []string{"каталог плагинов Managed Kubernetes не прочитан"})

	out, errOut, code = execCLI(t, "--json", "marketplace", "list", "ubuntu")
	if code != 0 {
		t.Fatalf("--json: exit %d: %s", code, errOut)
	}
	var got struct {
		Items    []map[string]any `json:"items"`
		Counts   map[string]int   `json:"counts"`
		Warnings []string         `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Items) != 1 || got.Counts["vm-os"] != 1 || len(got.Warnings) != 1 {
		t.Fatalf("%v: %s", err, out)
	}
	if d := got.Items[0]["deploy"].(map[string]any); d["tool"] != "provision" || got.Items[0]["available_in_project"] != true {
		t.Errorf("row: %v", got.Items[0])
	}

	// Только плагины, а mk8s недоступен, — ошибка.
	if _, _, code := execCLI(t, "marketplace", "list", "--kind", "k8s-addon"); code == 0 {
		t.Error("only addons, mk8s down: exit 0")
	}
}

func TestMarketplaceList_AddonBillableOmitted_EndToEnd(t *testing.T) {
	api := &addonAPI{
		addonsJSON: `{"addons":[
			{"name":"unknown-addon","displayName":"Unknown Addon","categories":["Сети"]},
			{"name":"free-addon","displayName":"Free Addon","categories":["Сети"],"isBillable":false},
			{"name":"paid-addon","displayName":"Paid Addon","categories":["Сети"],"isBillable":true}
		]}`,
	}
	withMarketplace(t, api)
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	checkJSON := func(surface, raw string) {
		t.Helper()
		var got struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s invalid JSON: %v (%s)", surface, err, raw)
		}
		byName := map[string]map[string]any{}
		for _, it := range got.Items {
			byName[it["name"].(string)] = it
		}
		if _, exists := byName["unknown-addon"]["billable"]; exists {
			t.Errorf("%s unknown-addon must omit billable, got %v", surface, byName["unknown-addon"])
		}
		if v, ok := byName["free-addon"]["billable"].(bool); !ok || v {
			t.Errorf("%s free-addon billable=%v, want false", surface, byName["free-addon"]["billable"])
		}
		if v, ok := byName["paid-addon"]["billable"].(bool); !ok || !v {
			t.Errorf("%s paid-addon billable=%v, want true", surface, byName["paid-addon"]["billable"])
		}
	}

	// CLI --json
	jsonOut, errOut, code := execCLI(t, "--json", "marketplace", "list", "--kind", "k8s-addon")
	if code != 0 {
		t.Fatalf("cli --json exit %d: %s", code, errOut)
	}
	checkJSON("cli --json marketplace list", jsonOut)

	// MCP tools/call
	srv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		return toolEngine(o)
	}, "test")
	declareStateDir(srv)
	ans, _ := roDecode(t, runStdio(t, srv, roRequest("tools/call", map[string]any{
		"name":      "marketplace_list",
		"arguments": map[string]any{"kind": "k8s-addon"},
	})))
	if ans.rpcErr != "" || ans.isErr {
		t.Fatalf("mcp marketplace_list failed: rpcErr=%q text=%s", ans.rpcErr, ans.text)
	}
	checkJSON("mcp marketplace_list", ans.text)

	// CLI RU and EN: mixed table shows "—" for omitted addon (never "нет"/"no");
	// solo query for omitted addon does not claim "нет"/"no" or print BILLABLE/ПЛАТНЫЙ.
	for _, lang := range []struct {
		code   string
		header string
		yes    string
		no     string
	}{
		{i18n.RU, "ПЛАТНЫЙ", "да", "нет"},
		{i18n.EN, "BILLABLE", "yes", "no"},
	} {
		t.Run(lang.code, func(t *testing.T) {
			i18n.SetLang(lang.code)
			out, errOut, code := execCLI(t, "marketplace", "list", "--kind", "k8s-addon")
			if code != 0 {
				t.Fatalf("cli %s exit %d: %s", lang.code, code, errOut)
			}
			for _, rowWant := range []struct {
				name string
				cell string
			}{
				{"unknown-addon", "—"},
				{"free-addon", lang.no},
				{"paid-addon", lang.yes},
			} {
				found := false
				for line := range strings.SplitSeq(out, "\n") {
					if strings.Contains(line, rowWant.name) {
						found = true
						beforeDeploy, _, ok := strings.Cut(line, "evo k8s add-addon")
						if !ok {
							t.Fatalf("%s row %q missing deploy command", lang.code, line)
						}
						fields := strings.Fields(beforeDeploy)
						if got := fields[len(fields)-1]; got != rowWant.cell {
							t.Errorf("%s %s billable cell = %q, want %q (line: %q)", lang.code, rowWant.name, got, rowWant.cell, line)
						}
					}
				}
				if !found {
					t.Errorf("%s missing row for %s:\n%s", lang.code, rowWant.name, out)
				}
			}

			solo, errOut, code := execCLI(t, "marketplace", "list", "--kind", "k8s-addon", "unknown-addon")
			if code != 0 {
				t.Fatalf("cli %s solo exit %d: %s", lang.code, code, errOut)
			}
			if !strings.Contains(solo, "unknown-addon") {
				t.Fatalf("cli %s solo missing unknown-addon:\n%s", lang.code, solo)
			}
			if strings.Contains(solo, lang.header) {
				t.Errorf("cli %s solo must omit %s column when all billable values are unknown:\n%s", lang.code, lang.header, solo)
			}
			for line := range strings.SplitSeq(solo, "\n") {
				if strings.Contains(line, "unknown-addon") {
					beforeDeploy, _, _ := strings.Cut(line, "evo k8s add-addon")
					for _, word := range strings.Fields(beforeDeploy) {
						if word == lang.no || word == lang.yes {
							t.Errorf("cli %s solo unknown-addon row claimed %q: %q", lang.code, word, line)
						}
					}
				}
			}
		})
	}
}
