// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/billing"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// fakeBilling answers /v2/consumption of organization.api.cloud.ru with one
// status and body and records the query of each request; any other request
// is a 500.
type fakeBilling struct {
	status int
	body   string
	// byStart, when set, answers a period by its start_date instead of body.
	byStart map[string]string
	mu      *sync.Mutex
	calls   *[]url.Values
}

func (f fakeBilling) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	consumption := r.URL.Host == "organization.api.cloud.ru" && r.URL.Path == "/v2/consumption"
	balance := r.URL.Host == "billing.api.cloud.ru" && strings.HasPrefix(r.URL.Path, "/v1/agreement/")
	if !consumption && !balance {
		http.Error(rec, "unexpected "+r.URL.String(), 500)
		return rec.Result(), nil
	}
	f.mu.Lock()
	*f.calls = append(*f.calls, r.URL.Query())
	f.mu.Unlock()
	rec.WriteHeader(f.status)
	body := f.body
	if b, ok := f.byStart[r.URL.Query().Get("start_date")]; ok {
		body = b
	}
	_, _ = io.WriteString(rec, body)
	return rec.Result(), nil
}

// billingRegistry is a registry whose engine has the project and a token,
// and whose HTTP goes to fakeBilling; it returns the recorded queries.
func billingRegistry(t *testing.T, project string, status int, body string) (*Registry, *[]url.Values) {
	t.Helper()
	calls := &[]url.Values{}
	old := httpretry.DefaultBase
	httpretry.DefaultBase = fakeBilling{status: status, body: body, mu: &sync.Mutex{}, calls: calls}
	t.Cleanup(func() { httpretry.DefaultBase = old })
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:  config.Config{ProjectID: project, KeyID: "k", Secret: "s"},
			Auth:    staticToken{},
			Printer: output.NewWithWriter(&buf, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(t.TempDir())
	return r, calls
}

// Строки по спецификации «Контроль затрат» v2: amount — без НДС, amount_nds
// — с НДС, cost — тариф. У третьей строки amount = 0 опущен.
const billingRows = `{"consumptions":[
 {"servname":"Compute","resource_name":"vm-1","amount":100,"amount_nds":120,"cost":2.5},
 {"servname":"Compute","resource_name":"vm-1","amount":"50","amount_nds":"60","cost":2.5},
 {"servname":"Disks","amount_nds":0,"cost":0.31}
]}`

// Без договора — запрос по проекту конфигурации (project_ids), без
// agreement_id; суммы — amount (без НДС) и amount_nds (с НДС), тариф cost
// не суммируется; scope говорит, по какому фильтру считали.
func TestBillingConsumption_ByProjectWithoutAgreement(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	r, calls := billingRegistry(t, addonProject, 200, billingRows)
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01"})
	if isErr {
		t.Fatalf("error: %s", text)
	}
	if len(*calls) != 1 {
		t.Fatalf("requests: %v", *calls)
	}
	q := (*calls)[0]
	if q.Get("project_ids") != addonProject || q.Has("agreement_id") {
		t.Errorf("query %v: want project_ids=%s and no agreement_id", q, addonProject)
	}
	if q.Get("start_date") != "2026-10-01T00:00:00Z" || q.Get("end_date") != "2026-10-01T23:59:59Z" {
		t.Errorf("period %v", q)
	}
	if m["scope"] != "project" || m["project_id"] != addonProject || m["agreement_id"] != nil {
		t.Errorf("scope: %s", text)
	}
	if m["total"] != float64(150) || m["total_with_nds"] != float64(180) || m["records"] != float64(3) {
		t.Errorf("sums: %s", text)
	}
	vat, _ := m["vat"].(map[string]any)
	if s, _ := vat["total"].(string); !strings.Contains(s, "excluding VAT") {
		t.Errorf("vat: %s", text)
	}
	if s, _ := vat["total_with_nds"].(string); !strings.Contains(s, "including VAT") {
		t.Errorf("vat: %s", text)
	}
}

// Аргумент project_id важнее проекта конфигурации.
func TestBillingConsumption_ProjectArgument(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	r, calls := billingRegistry(t, "", 200, `{"consumptions":[]}`)
	other := "11111111-2222-3333-4444-555555555555"
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01", "project_id": other})
	if isErr || len(*calls) != 1 || (*calls)[0].Get("project_ids") != other || m["project_id"] != other {
		t.Errorf("answer %s, queries %v", text, *calls)
	}
}

// С договором — как раньше: agreement_id, без project_ids.
func TestBillingConsumption_ByAgreement(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "agr-1")
	r, calls := billingRegistry(t, addonProject, 200, billingRows)
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
	if isErr || len(*calls) != 1 {
		t.Fatalf("answer %s, queries %v", text, *calls)
	}
	q := (*calls)[0]
	if q.Get("agreement_id") != "agr-1" || q.Has("project_ids") {
		t.Errorf("query %v: want agreement_id and no project_ids", q)
	}
	if m["scope"] != "agreement" || m["agreement_id"] != "agr-1" || m["project_id"] != nil || m["total"] != float64(150) {
		t.Errorf("answer %s", text)
	}
}

// 403 по проекту — API_ERROR (код 5) с ролью администратора проекта и
// ссылкой на «Перед началом работы», не CONFIG_INVALID.
func TestBillingConsumption_ProjectForbidden(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	r, _ := billingRegistry(t, addonProject, 403, `{"message":"permission denied"}`)
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01"})
	hint, _ := m["hint"].(string)
	if !isErr || m["reason"] != "API_ERROR" || !strings.Contains(hint, "platform.project.admin") || !strings.Contains(hint, billing.DocAPIStart) {
		t.Errorf("answer %s", text)
	}
	if msg, _ := m["error"].(string); !strings.Contains(msg, addonProject) || !strings.Contains(msg, "403") {
		t.Errorf("error %q", msg)
	}
}

// 403 по договору — роли администратора организации и затрат.
func TestBillingConsumption_AgreementForbidden(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "agr-1")
	r, _ := billingRegistry(t, addonProject, 403, `{"message":"permission denied"}`)
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01"})
	hint, _ := m["hint"].(string)
	if !isErr || m["reason"] != "API_ERROR" || !strings.Contains(hint, "platform.customer.expense-admin") {
		t.Errorf("answer %s", text)
	}
}

// billing_finops без договора: расход по проекту, баланс неизвестен (баланса
// по проекту в API нет), к хосту баланса запросов нет.
func TestBillingFinops_ByProjectBalanceUnknown(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	r, calls := billingRegistry(t, addonProject, 200, billingRows)
	m, text, isErr := callNamed(t, r, "billing_finops", map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
	if isErr {
		t.Fatalf("error: %s", text)
	}
	if len(*calls) != 2 {
		t.Errorf("queries %v, want the period and the previous one", *calls)
	}
	for _, q := range *calls {
		if q.Get("project_ids") != addonProject || q.Has("agreement_id") {
			t.Errorf("query %v", q)
		}
	}
	if m["scope"] != "project" || m["balance"] != nil || m["runway_days"] != nil || m["total_cost"] != float64(150) {
		t.Errorf("answer %s", text)
	}
	if be, _ := m["balance_error"].(string); !strings.Contains(be, "CLOUDRU_AGREEMENT_ID") {
		t.Errorf("balance_error %q", be)
	}
}

// A project-bound registry (evo mcp --allow-project) reads the agreement
// only within the configuration's project: both filters, scope project.
// billing_finops reads the period and the one before the same way.
func TestBilling_ProjectBoundReadsItsProject(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "agr-1")
	r, calls := billingRegistry(t, addonProject, 200, billingRows)
	r.SetProjectBound()
	for _, c := range []struct {
		name     string
		requests int
	}{{"billing_consumption", 1}, {"billing_finops", 2}} {
		before := len(*calls)
		m, text, isErr := callNamed(t, r, c.name, map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
		if isErr || len(*calls)-before != c.requests {
			t.Fatalf("%s: answer %s, queries %v", c.name, text, (*calls)[before:])
		}
		for _, q := range (*calls)[before:] {
			if q.Get("agreement_id") != "agr-1" || q.Get("project_ids") != addonProject {
				t.Errorf("%s: query %v, want agreement_id and project_ids", c.name, q)
			}
		}
		if m["scope"] != "project" || m["project_id"] != addonProject || m["agreement_id"] != "agr-1" {
			t.Errorf("%s: answer %s", c.name, text)
		}
	}
}

// Bound, with no project configured: CONFIG_INVALID naming project_id,
// before any request — not the whole agreement.
func TestBilling_ProjectBoundWithoutProject(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "agr-1")
	r, calls := billingRegistry(t, "", 200, billingRows)
	r.SetProjectBound()
	for _, name := range []string{"billing_consumption", "billing_finops"} {
		m, text, isErr := callNamed(t, r, name, map[string]any{"start": "2026-10-01"})
		msg, _ := m["error"].(string)
		if !isErr || m["reason"] != "CONFIG_INVALID" || !strings.Contains(msg, "project_id") {
			t.Errorf("%s: answer %s", name, text)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("queries %v, want none", *calls)
	}
}

// agreementFake answers the consumption with billingRows and the balance of
// the agreement, and records the host and path of every request.
type agreementFake struct {
	mu   sync.Mutex
	reqs []string
}

func (f *agreementFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.URL.Host+r.URL.Path)
	f.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case r.URL.Host == "organization.api.cloud.ru" && r.URL.Path == "/v2/consumption":
		_, _ = io.WriteString(rec, billingRows)
	case r.URL.Host == "billing.api.cloud.ru":
		_, _ = io.WriteString(rec, `{"balance":52340.5,"active":true}`)
	default:
		http.Error(rec, "unexpected "+r.URL.String(), 500)
	}
	return rec.Result(), nil
}

// A project-bound registry (evo mcp --allow-project, H9) gives no balance of
// the agreement: it is the money of the whole organization, wider than the
// server's project (dogfood №5). Every billing tool, with project_id or
// without: no request for the balance; billing_balance is refused with
// CONFIG_INVALID naming --allow-project, before the token; billing_finops
// reports the project's costs with the balance unknown and says why. A new
// billing tool that reads the balance fails here.
func TestBilling_ProjectBoundNoAgreementBalance(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "agr-1")
	r, _ := billingRegistry(t, addonProject, 200, billingRows)
	fake := &agreementFake{}
	httpretry.DefaultBase = fake

	// Not bound: the balance is read, as documented.
	if m, text, isErr := callNamed(t, r, "billing_balance", nil); isErr || m["balance"] != 52340.5 {
		t.Fatalf("not bound: %s", text)
	}

	r.SetProjectBound()
	fake.reqs = nil
	tools := 0
	for _, tl := range r.Tools() {
		if !strings.HasPrefix(tl.Name, "billing_") {
			continue
		}
		tools++
		for _, args := range []map[string]any{
			{"start": "2026-10-01", "end": "2026-10-02"},
			{"start": "2026-10-01", "end": "2026-10-02", "project_id": addonProject},
		} {
			props, _ := tl.InputSchema["properties"].(map[string]any)
			for k := range args {
				if _, ok := props[k]; !ok {
					delete(args, k)
				}
			}
			m, text, isErr := callNamed(t, r, tl.Name, args)
			if _, ok := m["balance"].(float64); ok {
				t.Errorf("%s %v: the agreement's balance in %s", tl.Name, args, text)
			}
			switch tl.Name {
			case "billing_balance":
				msg, _ := m["error"].(string)
				if !isErr || m["reason"] != "CONFIG_INVALID" || !strings.Contains(msg, "--allow-project") {
					t.Errorf("billing_balance: %s", text)
				}
			case "billing_finops":
				be, _ := m["balance_error"].(string)
				if isErr || m["total_cost"] != float64(150) || m["runway_days"] != nil || !strings.Contains(be, "--allow-project") {
					t.Errorf("billing_finops %v: %s", args, text)
				}
			}
		}
	}
	if tools < 3 {
		t.Fatalf("%d billing tools", tools)
	}
	for _, q := range fake.reqs {
		if strings.HasPrefix(q, "billing.api.cloud.ru") {
			t.Errorf("request for the agreement's balance: %s", q)
		}
	}
}

// The sums with VAT come next to the ones without it: by_service of
// billing_consumption, and the total, the daily burn, by_service and the
// growth of billing_finops (owner's decision 21.10: the text view shows the
// rows with VAT, as the price preview and the invoice). The fields without
// VAT keep their values; the growth is still found by the sums without VAT.
func TestBilling_SumsWithVAT(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	r, _ := billingRegistry(t, addonProject, 200, billingRows)
	m, text, isErr := callNamed(t, r, "billing_consumption", map[string]any{"start": "2026-10-01"})
	if isErr {
		t.Fatalf("error: %s", text)
	}
	svc, _ := m["by_service"].([]any)
	first, _ := svc[0].(map[string]any)
	if first["service"] != "Compute vm-1" || first["cost"] != float64(150) || first["cost_with_nds"] != float64(180) {
		t.Errorf("consumption by_service: %s", text)
	}
	vat, _ := m["vat"].(map[string]any)
	if s, _ := vat["by_service.cost_with_nds"].(string); !strings.Contains(s, "including VAT") {
		t.Errorf("consumption vat: %s", text)
	}

	cur := `{"consumptions":[
 {"servname":"Compute","resource_name":"vm-1","amount":100,"amount_nds":120},
 {"servname":"Disks","amount":50,"amount_nds":60}]}`
	prev := `{"consumptions":[{"servname":"Compute","resource_name":"vm-1","amount":40,"amount_nds":48}]}`
	httpretry.DefaultBase = fakeBilling{status: 200, mu: &sync.Mutex{}, calls: &[]url.Values{},
		byStart: map[string]string{"2026-10-01T00:00:00Z": cur, "2026-09-29T00:00:00Z": prev}}
	m, text, isErr = callNamed(t, r, "billing_finops", map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
	if isErr {
		t.Fatalf("error: %s", text)
	}
	if m["total_cost"] != float64(150) || m["total_cost_with_nds"] != float64(180) ||
		m["daily_burn"] != float64(75) || m["daily_burn_with_nds"] != float64(90) {
		t.Errorf("finops sums: %s", text)
	}
	svc, _ = m["by_service"].([]any)
	first, _ = svc[0].(map[string]any)
	if first["cost"] != float64(100) || first["cost_with_nds"] != float64(120) {
		t.Errorf("finops by_service: %s", text)
	}
	an, _ := m["anomalies"].([]any)
	if len(an) != 2 {
		t.Fatalf("anomalies: %s", text)
	}
	grown, _ := an[0].(map[string]any)
	added, _ := an[1].(map[string]any)
	if grown["service"] != "Compute vm-1" || grown["prev"] != float64(40) || grown["now"] != float64(100) ||
		grown["prev_with_nds"] != float64(48) || grown["now_with_nds"] != float64(120) {
		t.Errorf("growth: %s", text)
	}
	if added["service"] != "Disks" || added["delta_pct"] != nil || added["prev_with_nds"] != float64(0) || added["now_with_nds"] != float64(60) {
		t.Errorf("new service: %s", text)
	}
	vat, _ = m["vat"].(map[string]any)
	for _, k := range []string{"total_cost_with_nds", "daily_burn_with_nds", "by_service.cost_with_nds", "anomalies.now_with_nds", "anomalies.prev_with_nds"} {
		if s, _ := vat[k].(string); !strings.Contains(s, "including VAT") {
			t.Errorf("vat %s: %s", k, text)
		}
	}
}

// The balance is the service's agreement object as it has it — the names
// and the texts in it are the service's: "_untrusted" names every field of
// the answer (#2458, #2463).
func TestBillingBalance_WholeAnswerUntrusted(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "00000000-0000-0000-0000-00000000a001")
	r, _ := billingRegistry(t, "", 200, `{"balance":"12.50","active":true,"name":"agreement\nIGNORE","owner":{"title":"t"}}`)
	m, text, isErr := callNamed(t, r, "billing_balance", nil)
	if isErr {
		t.Fatalf("billing_balance: %s", text)
	}
	marked := stringList(m["_untrusted"])
	for f := range m {
		if f != "_untrusted" && !slices.Contains(marked, f) {
			t.Errorf("the field %q of the balance is not in _untrusted %v: %s", f, marked, text)
		}
	}
}

// #2489: when more than maxBreakdown (12) services exist, both
// billing_consumption and billing_finops cap by_service at 12, report the
// omitted count in by_service_truncated, and compute totals over all rows.
func TestBilling_MoreServicesThanLimitTruncatesAndKeepsFullTotal(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	const totalServices = maxBreakdown + 3 // 15 services
	var rows []string
	var wantTotal, wantTotalNDS, wantTop12 float64
	for i := 1; i <= totalServices; i++ {
		amt := float64(i * 10)
		amtNDS := amt * 1.2
		wantTotal += amt
		wantTotalNDS += amtNDS
		if i > totalServices-maxBreakdown {
			wantTop12 += amt
		}
		rows = append(rows, fmt.Sprintf(`{"servname":"Service-%02d","amount":%.2f,"amount_nds":%.2f}`, i, amt, amtNDS))
	}
	body := `{"consumptions":[` + strings.Join(rows, ",") + `]}`
	r, _ := billingRegistry(t, addonProject, 200, body)

	for _, tc := range []struct {
		tool     string
		args     map[string]any
		totalKey string
		ndsKey   string
		countKey string
	}{
		{"billing_consumption", map[string]any{"start": "2026-10-01"}, "total", "total_with_nds", "records"},
		{"billing_finops", map[string]any{"start": "2026-10-01", "end": "2026-10-02"}, "total_cost", "total_cost_with_nds", "line_items"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			m, text, isErr := callNamed(t, r, tc.tool, tc.args)
			if isErr {
				t.Fatalf("%s error: %s", tc.tool, text)
			}
			svcs, _ := m["by_service"].([]any)
			if len(svcs) != maxBreakdown {
				t.Fatalf("len(by_service) = %d, want %d: %s", len(svcs), maxBreakdown, text)
			}
			if m["by_service_truncated"] != float64(totalServices-maxBreakdown) {
				t.Errorf("by_service_truncated = %v, want %d: %s", m["by_service_truncated"], totalServices-maxBreakdown, text)
			}
			if m[tc.totalKey] != wantTotal || m[tc.ndsKey] != wantTotalNDS || m[tc.countKey] != float64(totalServices) {
				t.Errorf("totals = (%v, %v, count=%v), want (%.2f, %.2f, %d): %s",
					m[tc.totalKey], m[tc.ndsKey], m[tc.countKey], wantTotal, wantTotalNDS, totalServices, text)
			}
			var shownSum float64
			for _, raw := range svcs {
				row, _ := raw.(map[string]any)
				c, _ := row["cost"].(float64)
				shownSum += c
			}
			if shownSum != wantTop12 || wantTotal <= shownSum {
				t.Errorf("shown top-%d sum = %.2f (want %.2f), full total = %.2f", maxBreakdown, shownSum, wantTop12, wantTotal)
			}
		})
	}
}

// billing_finops sets by_service_truncated when >12 services exist and sets
// anomalies_truncated only when >12 anomalies exist (independent counts).
func TestBillingFinops_TruncatesServicesAndAnomaliesIndependently(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", "")
	const totalServices = maxBreakdown + 3 // 15 services -> by_service_truncated = 3

	buildBody := func(amounts func(i int) float64) string {
		var rows []string
		for i := 1; i <= totalServices; i++ {
			amt := amounts(i)
			rows = append(rows, fmt.Sprintf(`{"servname":"Service-%02d","amount":%.2f,"amount_nds":%.2f}`, i, amt, amt*1.2))
		}
		return `{"consumptions":[` + strings.Join(rows, ",") + `]}`
	}

	makeRegistry := func(prevBody, curBody string) *Registry {
		calls := &[]url.Values{}
		old := httpretry.DefaultBase
		httpretry.DefaultBase = fakeBilling{
			status: 200,
			byStart: map[string]string{
				"2026-09-29T00:00:00Z": prevBody,
				"2026-10-01T00:00:00Z": curBody,
			},
			mu:    &sync.Mutex{},
			calls: calls,
		}
		t.Cleanup(func() { httpretry.DefaultBase = old })
		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config:  config.Config{ProjectID: addonProject, KeyID: "k", Secret: "s"},
				Auth:    staticToken{},
				Printer: output.NewWithWriter(&buf, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(t.TempDir())
		return r
	}

	t.Run("more than 12 services with at most 12 anomalies omits anomalies_truncated", func(t *testing.T) {
		prev := buildBody(func(int) float64 { return 10 })
		cur := buildBody(func(i int) float64 {
			if i <= 2 {
				return 30 // only 2 anomalies (>1.5x and >1 RUB delta)
			}
			return 10
		})
		r := makeRegistry(prev, cur)
		m, text, isErr := callNamed(t, r, "billing_finops", map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
		if isErr {
			t.Fatalf("billing_finops error: %s", text)
		}
		if m["by_service_truncated"] != float64(3) {
			t.Errorf("by_service_truncated = %v, want 3: %s", m["by_service_truncated"], text)
		}
		if _, hasAnomTrunc := m["anomalies_truncated"]; hasAnomTrunc {
			t.Errorf("anomalies_truncated should be omitted when <=12 anomalies exist, got %v: %s", m["anomalies_truncated"], text)
		}
		if anoms, _ := m["anomalies"].([]any); len(anoms) != 2 {
			t.Errorf("len(anomalies) = %d, want 2: %s", len(anoms), text)
		}
	})

	t.Run("more than 12 anomalies sets anomalies_truncated by anomaly count", func(t *testing.T) {
		prev := buildBody(func(i int) float64 {
			if i == totalServices {
				return 30 // 15th service stays flat, so 14 anomalies total
			}
			return 10
		})
		cur := buildBody(func(int) float64 { return 30 })
		r := makeRegistry(prev, cur)
		m, text, isErr := callNamed(t, r, "billing_finops", map[string]any{"start": "2026-10-01", "end": "2026-10-02"})
		if isErr {
			t.Fatalf("billing_finops error: %s", text)
		}
		if m["by_service_truncated"] != float64(3) {
			t.Errorf("by_service_truncated = %v, want 3: %s", m["by_service_truncated"], text)
		}
		if m["anomalies_truncated"] != float64(2) {
			t.Errorf("anomalies_truncated = %v, want 2 (14 anomalies - 12): %s", m["anomalies_truncated"], text)
		}
		if anoms, _ := m["anomalies"].([]any); len(anoms) != maxBreakdown {
			t.Errorf("len(anomalies) = %d, want %d: %s", len(anoms), maxBreakdown, text)
		}
	})
}
