// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// tariffSnapshot is a public Cloud.ru tariff as evo prices by it: the page,
// its version, the date it came in force, and its lines.
type tariffSnapshot struct {
	URL     string       `json:"url"`
	Version string       `json:"version"`
	InForce string       `json:"in_force"`
	Rates   []tariffRate `json:"rates"`
}

// tariffRate is a line of a tariff: what is billed, by which unit and
// period, at which price with and without VAT (as the page writes them).
type tariffRate struct {
	Name       string `json:"name"`
	Unit       string `json:"unit"`
	Period     string `json:"period"`
	WithVAT    string `json:"with_vat"`
	WithoutVAT string `json:"without_vat"`
}

const pgTariffSnapshot = "testdata/tariff-managed-postgresql.json"

func loadTariffSnapshot(t *testing.T, path string) tariffSnapshot {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s tariffSnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return s
}

var (
	tariffTag        = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<[^>]+>`)
	tariffVersion    = regexp.MustCompile(`^Версия (\S+)$`)
	tariffInForce    = regexp.MustCompile(`^Вступление в силу: (.+)$`)
	tariffUnitPeriod = regexp.MustCompile(`^([^/\s]+)\s*/\s*([^/\s]+)$`)
	tariffPrice      = regexp.MustCompile(`^\d+(,\d+)?$`)
)

func isTariffTableHeader(lines []string, i int) bool {
	if i+4 >= len(lines) {
		return false
	}
	return lines[i] == "Наименование работ, услуг" &&
		lines[i+1] == "Единица / Период тарификации" &&
		strings.HasPrefix(lines[i+2], "Цена с НДС") &&
		strings.HasPrefix(lines[i+3], "Цена, без НДС") &&
		strings.HasPrefix(lines[i+4], "НДС")
}

// parseTariffPage reads a tariff page of cloud.ru/documents/tariffs: its
// text lines carry «Версия N», «Вступление в силу: …» and a 5-column table
// whose rows are name, «unit / period», price with VAT, without VAT, VAT.
func parseTariffPage(page string) (tariffSnapshot, error) {
	var s tariffSnapshot
	var lines []string
	for _, l := range strings.Split(html.UnescapeString(tariffTag.ReplaceAllString(page, "\n")), "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, l)
		}
	}
	headerEnd := -1
	for i, l := range lines {
		if m := tariffVersion.FindStringSubmatch(l); m != nil && s.Version == "" {
			s.Version = m[1]
		}
		if m := tariffInForce.FindStringSubmatch(l); m != nil && s.InForce == "" {
			s.InForce = m[1]
		}
		if headerEnd < 0 && isTariffTableHeader(lines, i) {
			headerEnd = i + 5
		}
	}
	if headerEnd < 0 {
		return s, fmt.Errorf("no 5-column tariff table header (version %q, date in force %q) — the page changed its form", s.Version, s.InForce)
	}
	for j := headerEnd; j < len(lines); j += 5 {
		if j+1 >= len(lines) {
			break
		}
		m := tariffUnitPeriod.FindStringSubmatch(lines[j+1])
		if m == nil {
			if (j+2 < len(lines) && tariffPrice.MatchString(lines[j+2])) ||
				(j+3 < len(lines) && tariffPrice.MatchString(lines[j+3])) {
				return s, fmt.Errorf("row %q: unit/period is %q — the table changed its form", lines[j], lines[j+1])
			}
			break
		}
		if j+4 >= len(lines) {
			return s, fmt.Errorf("row %q: truncated row (%d trailing lines) — the table changed its form", lines[j], len(lines)-j)
		}
		r := tariffRate{
			Name:       lines[j],
			Unit:       m[1],
			Period:     m[2],
			WithVAT:    lines[j+2],
			WithoutVAT: lines[j+3],
		}
		vat := lines[j+4]
		if !tariffPrice.MatchString(r.WithVAT) || !tariffPrice.MatchString(r.WithoutVAT) || !tariffPrice.MatchString(vat) {
			return s, fmt.Errorf("row %q: the prices are %q, %q and VAT %q — the table changed its form", r.Name, r.WithVAT, r.WithoutVAT, vat)
		}
		s.Rates = append(s.Rates, r)
	}
	if s.Version == "" || s.InForce == "" || len(s.Rates) == 0 {
		return s, fmt.Errorf("no version (%q), date in force (%q) or rates (%d) — the page changed its form", s.Version, s.InForce, len(s.Rates))
	}
	return s, nil
}

func checkTariffSnapshot(got, want tariffSnapshot) []string {
	var errs []string
	if got.Version != want.Version || got.InForce != want.InForce {
		errs = append(errs, fmt.Sprintf("%s: version %s in force %s, the snapshot has %s in force %s — a new tariff: update the card of pricing and %s together", want.URL, got.Version, got.InForce, want.Version, want.InForce, pgTariffSnapshot))
	}
	if fmt.Sprint(got.Rates) != fmt.Sprint(want.Rates) {
		errs = append(errs, fmt.Sprintf("%s: the rates differ from %s\npage:     %v\nsnapshot: %v", want.URL, pgTariffSnapshot, got.Rates, want.Rates))
	}
	return errs
}

// The price of PostgreSQL before consent is reckoned from a tariff card
// (release plan 1.6, «Цена PostgreSQL до согласия»; owner's decision 29.10,
// #570): an old card is a wrong price the person agrees to. The public
// page is checked against the snapshot the card is made from — its
// version, date in force and every line: a new version or another rate
// fails, and the card and the snapshot change together. The page is on
// the network: EVO_LIVE_TARIFFS=1, in job contract once a week and by hand
// before a release candidate (TestWorkflows_ContractChecksTheTariff).
func TestLive_TariffPageMatchesSnapshot(t *testing.T) {
	if os.Getenv("EVO_LIVE_TARIFFS") != "1" {
		t.Skip("network: EVO_LIVE_TARIFFS=1 (job contract)")
	}
	want := loadTariffSnapshot(t, pgTariffSnapshot)
	page, err := fetchTariffPage(want.URL)
	if err != nil {
		// One more try: the site drops a request now and then.
		page, err = fetchTariffPage(want.URL)
	}
	if err != nil {
		t.Fatalf("%s: %v", want.URL, err)
	}
	got, err := parseTariffPage(page)
	if err != nil {
		t.Fatalf("%s: %v", want.URL, err)
	}
	got.URL = want.URL
	for _, msg := range checkTariffSnapshot(got, want) {
		t.Error(msg)
	}
}

func fetchTariffPage(u string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	// Without a User-Agent the site answers 403 (register, documentation
	// portal).
	req.Header.Set("User-Agent", "evo-tariff-check")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET answers %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return string(b), err
}

// The parse of a tariff page, offline: the snapshot is what the 5-column
// page gives, a broken or truncated table fails parseTariffPage, and a
// changed rate, version, date or row count fails checkTariffSnapshot.
func TestTariffPage_Parse(t *testing.T) {
	want := loadTariffSnapshot(t, pgTariffSnapshot)
	buildPage := func(version, inForce string, rates []tariffRate) string {
		var b strings.Builder
		b.WriteString("<html><body><h1>Тарифы</h1><div>Версия " + version + "</div><p>Вступление в силу: " + inForce + "</p>")
		b.WriteString(`<div role="row"><div role="columnheader">Наименование работ, услуг</div><div role="columnheader">Единица / Период тарификации</div><div role="columnheader">Цена с НДС*, руб.</div><div role="columnheader">Цена, без НДС, руб.</div><div role="columnheader">НДС* (22%), руб.</div></div>`)
		for _, r := range rates {
			fmt.Fprintf(&b, `<div role="row"><div role="cell">%s</div><div role="cell">%s / %s</div><div role="cell">%s</div><div role="cell">%s</div><div role="cell">0,01</div></div>`,
				html.EscapeString(r.Name), r.Unit, r.Period, r.WithVAT, r.WithoutVAT)
		}
		b.WriteString(`<p>Примечание</p><p>«*» — если применимо.</p><script>var x = 'шт. / час';</script></body></html>`)
		return b.String()
	}

	page := buildPage(want.Version, want.InForce, want.Rates)
	got, err := parseTariffPage(page)
	if err != nil {
		t.Fatal(err)
	}
	got.URL = want.URL
	if errs := checkTariffSnapshot(got, want); len(errs) != 0 {
		t.Fatalf("parsed %+v, want %+v: %v", got, want, errs)
	}

	t.Run("rejects_broken_pages", func(t *testing.T) {
		truncatedTrailing := "<html><body><div>Версия " + want.Version + "</div><p>Вступление в силу: " + want.InForce + "</p>" +
			"<table><thead><tr><th>Наименование работ, услуг</th><th>Единица / Период тарификации</th><th>Цена с НДС*, руб.</th><th>Цена, без НДС, руб.</th><th>НДС* (22%), руб.</th></tr></thead>" +
			"<tbody><tr><td>" + html.EscapeString(want.Rates[0].Name) + "</td><td>" + want.Rates[0].Unit + " / " + want.Rates[0].Period + "</td><td>" + want.Rates[0].WithVAT + "</td></tr></tbody></table></body></html>"

		var oldLayout strings.Builder
		oldLayout.WriteString("<html><body><div>Версия " + want.Version + "</div><p>Вступление в силу: " + want.InForce + "</p><table>")
		for i, r := range want.Rates {
			fmt.Fprintf(&oldLayout, "<tr><td>%d.</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>0</td></tr>",
				i+1, html.EscapeString(r.Name), r.Unit, r.Period, r.WithVAT, r.WithoutVAT)
		}
		oldLayout.WriteString("</table></body></html>")

		cases := []struct {
			name string
			html string
		}{
			{
				name: "missing_price",
				html: strings.Replace(page, want.Rates[0].WithVAT, "по запросу", 1),
			},
			{
				name: "truncated_row_missing_vat",
				html: strings.Replace(page, `<div role="cell">0,01</div>`, "", 1),
			},
			{
				name: "truncated_trailing_row",
				html: truncatedTrailing,
			},
			{
				name: "broken_unit_period",
				html: strings.Replace(page, want.Rates[0].Unit+" / "+want.Rates[0].Period, want.Rates[0].Unit, 1),
			},
			{
				name: "old_7_column_layout",
				html: oldLayout.String(),
			},
			{
				name: "no_tariff_page",
				html: "<html>moved</html>",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if parsed, err := parseTariffPage(tc.html); err == nil {
					t.Errorf("%s: parsed without an error: %+v", tc.name, parsed)
				}
			})
		}
	})

	t.Run("rejects_snapshot_drift", func(t *testing.T) {
		wrongRate := append([]tariffRate(nil), want.Rates...)
		wrongRate[0].WithVAT = "9,99999"

		cases := []struct {
			name string
			html string
		}{
			{
				name: "wrong_rate",
				html: buildPage(want.Version, want.InForce, wrongRate),
			},
			{
				name: "truncated_table_dropped_row",
				html: buildPage(want.Version, want.InForce, want.Rates[:len(want.Rates)-1]),
			},
			{
				name: "changed_version",
				html: buildPage("999999", want.InForce, want.Rates),
			},
			{
				name: "changed_in_force",
				html: buildPage(want.Version, "1 октября 2026 г.", want.Rates),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				parsed, err := parseTariffPage(tc.html)
				if err != nil {
					t.Fatalf("%s: expected parseTariffPage to succeed before snapshot comparison, got error: %v", tc.name, err)
				}
				parsed.URL = want.URL
				if errs := checkTariffSnapshot(parsed, want); len(errs) == 0 {
					t.Errorf("%s: snapshot check passed on drifted tariff: %+v", tc.name, parsed)
				}
			})
		}
	})
}
