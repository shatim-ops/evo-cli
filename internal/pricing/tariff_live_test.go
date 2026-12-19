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
const dnsTariffSnapshot = "testdata/tariff-evolution-dns.json"

func TestDNSZoneRateMatchesSnapshot(t *testing.T) {
	s := loadTariffSnapshot(t, dnsTariffSnapshot)
	if s.Version != dnsTariffVersion || s.InForce != "28 сентября 2026 г." || dnsTariffDate != "28.09.2026" {
		t.Fatalf("DNS tariff snapshot version %s (%s), card %s (%s)", s.Version, s.InForce, dnsTariffVersion, dnsTariffDate)
	}
	for _, zone := range []struct {
		name    string
		private bool
	}{{"Evolution DNS Приватная доменная зона", true}, {"Evolution DNS Публичная доменная зона", false}} {
		e := EstimateDNSZone(zone.private)
		found := false
		for _, rate := range s.Rates {
			if rate.Name == zone.name {
				found = rate.Unit == "шт." && rate.Period == "день" && rate.WithVAT == strings.ReplaceAll(fmt.Sprintf("%.3f", e.DailyRub), ".", ",")
			}
		}
		if !found {
			t.Errorf("%s: snapshot has no matching rate for %.3f RUB per zone per day", zone.name, e.DailyRub)
		}
		if e.TotalMonthlyRub != 33.40 || e.Currency != "RUB" {
			t.Errorf("%s: zone cost for 730 hours: %+v", zone.name, e)
		}
	}
}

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
	tariffIgnored    = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>|<style\b[^>]*>.*?</style>|<!--.*?-->`)
	tariffVersion    = regexp.MustCompile(`^Версия (\S+)$`)
	tariffInForce    = regexp.MustCompile(`^Вступление в силу: (.+)$`)
	tariffUnitPeriod = regexp.MustCompile(`^([^/\s]+(?: [^/\s]+)*)\s*/\s*([^/\s]+)$`)
	tariffPrice      = regexp.MustCompile(`^\d+(,\d+)?$`)
)

var htmlVoidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

func isRubHeader(header, prefix string) bool {
	return strings.HasPrefix(header, prefix) && strings.HasSuffix(header, ", руб.")
}

func isTariffTableHeader(cells []string) bool {
	if len(cells) != 5 {
		return false
	}
	return cells[0] == "Наименование работ, услуг" &&
		cells[1] == "Единица / Период тарификации" &&
		isRubHeader(cells[2], "Цена с НДС") &&
		isRubHeader(cells[3], "Цена, без НДС") &&
		isRubHeader(cells[4], "НДС")
}

func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isHTMLTagStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '/' || c == '!' || c == '?'
}

// nextHTMLTag locates the next HTML tag <...> in s at or after from,
// skipping '>' inside quoted attribute values.
func nextHTMLTag(s string, from int) (start, end int, ok bool) {
	for from < len(s) {
		i := strings.IndexByte(s[from:], '<')
		if i < 0 {
			return 0, 0, false
		}
		start = from + i
		if start+1 >= len(s) || !isHTMLTagStart(s[start+1]) {
			from = start + 1
			continue
		}
		var quote byte
		for j := start + 1; j < len(s); j++ {
			c := s[j]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				continue
			}
			if c == '"' || c == '\'' {
				quote = c
				continue
			}
			if c == '>' {
				return start, j + 1, true
			}
		}
		return 0, 0, false
	}
	return 0, 0, false
}

func stripHTMLTags(s, sep string) string {
	var b strings.Builder
	pos := 0
	for {
		start, end, ok := nextHTMLTag(s, pos)
		if !ok {
			b.WriteString(s[pos:])
			break
		}
		b.WriteString(s[pos:start])
		b.WriteString(sep)
		pos = end
	}
	return b.String()
}

func parseHTMLTag(raw string) (name string, closing, selfClosing bool) {
	if len(raw) < 3 {
		return "", false, false
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" || inner[0] == '!' || inner[0] == '?' {
		return "", false, false
	}
	if inner[0] == '/' {
		closing = true
		inner = strings.TrimSpace(inner[1:])
	} else if strings.HasSuffix(inner, "/") {
		selfClosing = true
	}
	k := 0
	for k < len(inner) && !isHTMLSpace(inner[k]) && inner[k] != '/' {
		k++
	}
	name = strings.ToLower(inner[:k])
	if !closing && htmlVoidTags[name] {
		selfClosing = true
	}
	return name, closing, selfClosing
}

func htmlAttr(rawTag, want string) string {
	if len(rawTag) < 3 {
		return ""
	}
	s := rawTag[1 : len(rawTag)-1]
	s = strings.TrimSuffix(s, "/")
	i := 0
	for i < len(s) && isHTMLSpace(s[i]) {
		i++
	}
	for i < len(s) && !isHTMLSpace(s[i]) {
		i++
	}
	for i < len(s) {
		for i < len(s) && isHTMLSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		nameStart := i
		for i < len(s) && !isHTMLSpace(s[i]) && s[i] != '=' {
			i++
		}
		name := s[nameStart:i]
		for i < len(s) && isHTMLSpace(s[i]) {
			i++
		}
		val := ""
		if i < len(s) && s[i] == '=' {
			i++
			for i < len(s) && isHTMLSpace(s[i]) {
				i++
			}
			if i < len(s) && (s[i] == '"' || s[i] == '\'') {
				q := s[i]
				i++
				valStart := i
				for i < len(s) && s[i] != q {
					i++
				}
				val = s[valStart:i]
				if i < len(s) {
					i++
				}
			} else {
				valStart := i
				for i < len(s) && !isHTMLSpace(s[i]) {
					i++
				}
				val = s[valStart:i]
			}
		} else if nameStart == i {
			i++
		}
		if strings.EqualFold(name, want) {
			return html.UnescapeString(strings.TrimSpace(val))
		}
	}
	return ""
}

func isTableRowTag(name, rawTag string) bool {
	if name == "tr" {
		return true
	}
	if strings.EqualFold(htmlAttr(rawTag, "role"), "row") {
		return true
	}
	testID := htmlAttr(rawTag, "data-test-id")
	return testID == "table__header-row" || testID == "table__body-row"
}

func isTableCellTag(name, rawTag string) bool {
	if name == "td" || name == "th" {
		return true
	}
	switch strings.ToLower(htmlAttr(rawTag, "role")) {
	case "cell", "columnheader", "gridcell", "rowheader":
		return true
	}
	testID := htmlAttr(rawTag, "data-test-id")
	return testID == "table__header-cell" || testID == "table__body-cell"
}

type htmlTableRow struct {
	tableID   int
	ancestors []int
	cells     []string
}

func (r htmlTableRow) inContainer(containerID int) bool {
	if containerID == 0 {
		return true
	}
	for _, id := range r.ancestors {
		if id == containerID {
			return true
		}
	}
	return false
}

type htmlStackElem struct {
	id      int
	tag     string
	isTable bool
	isGroup bool
}

func extractTableRows(cleaned string) []htmlTableRow {
	var (
		rows            []htmlTableRow
		stack           []htmlStackElem
		nextID          = 1
		activeRow       *htmlTableRow
		activeRowDepth  = -1
		activeCellDepth = -1
		activeCellStart = 0
	)
	tableIDForRow := func(ancestors []htmlStackElem) int {
		for k := len(ancestors) - 1; k >= 0; k-- {
			if ancestors[k].isTable {
				return ancestors[k].id
			}
		}
		if len(ancestors) == 0 {
			return 0
		}
		if ancestors[len(ancestors)-1].isGroup && len(ancestors) >= 2 {
			return ancestors[len(ancestors)-2].id
		}
		return ancestors[len(ancestors)-1].id
	}
	ancestorIDs := func(ancestors []htmlStackElem) []int {
		ids := make([]int, len(ancestors))
		for i, a := range ancestors {
			ids[i] = a.id
		}
		return ids
	}
	popTo := func(k, pos int) {
		if activeCellDepth >= k && activeRow != nil {
			cell := strings.Join(strings.Fields(html.UnescapeString(stripHTMLTags(cleaned[activeCellStart:pos], " "))), " ")
			activeRow.cells = append(activeRow.cells, cell)
			activeCellDepth = -1
		}
		if activeRowDepth >= k && activeRow != nil {
			rows = append(rows, *activeRow)
			activeRow = nil
			activeRowDepth = -1
		}
		stack = stack[:k]
	}

	pos := 0
	for {
		start, end, ok := nextHTMLTag(cleaned, pos)
		if !ok {
			break
		}
		pos = end
		rawTag := cleaned[start:end]
		name, closing, selfClosing := parseHTMLTag(rawTag)
		if name == "" {
			continue
		}
		if closing {
			for k := len(stack) - 1; k >= 0; k-- {
				if stack[k].tag == name {
					popTo(k, start)
					break
				}
			}
			continue
		}

		if activeCellDepth >= 0 && (name == "td" || name == "th") &&
			(stack[activeCellDepth].tag == "td" || stack[activeCellDepth].tag == "th") {
			popTo(activeCellDepth, start)
		}
		if activeRowDepth >= 0 && name == "tr" && stack[activeRowDepth].tag == "tr" {
			popTo(activeRowDepth, start)
		}

		if activeRow == nil && isTableRowTag(name, rawTag) {
			tid := tableIDForRow(stack)
			ancs := ancestorIDs(stack)
			if selfClosing {
				rows = append(rows, htmlTableRow{tableID: tid, ancestors: ancs})
				continue
			}
			elem := htmlStackElem{id: nextID, tag: name}
			nextID++
			stack = append(stack, elem)
			activeRowDepth = len(stack) - 1
			activeRow = &htmlTableRow{tableID: tid, ancestors: ancs}
			continue
		}
		if activeRow != nil && activeCellDepth < 0 && isTableCellTag(name, rawTag) {
			if selfClosing {
				activeRow.cells = append(activeRow.cells, "")
				continue
			}
			elem := htmlStackElem{id: nextID, tag: name}
			nextID++
			stack = append(stack, elem)
			activeCellDepth = len(stack) - 1
			activeCellStart = end
			continue
		}
		if selfClosing {
			continue
		}
		role := strings.ToLower(htmlAttr(rawTag, "role"))
		elem := htmlStackElem{
			id:      nextID,
			tag:     name,
			isTable: name == "table" || role == "table" || role == "grid",
			isGroup: name == "thead" || name == "tbody" || name == "tfoot" || role == "rowgroup",
		}
		nextID++
		stack = append(stack, elem)
	}
	popTo(0, len(cleaned))
	return rows
}

// parseTariffPage reads a tariff page of cloud.ru/documents/tariffs: its
// text lines carry «Версия N», «Вступление в силу: …» and a 5-column ruble
// table whose rows are name, «unit / period», price with VAT, without VAT, VAT.
func parseTariffPage(page string) (tariffSnapshot, error) {
	var s tariffSnapshot
	cleaned := tariffIgnored.ReplaceAllString(page, "\n")
	for _, l := range strings.Split(html.UnescapeString(stripHTMLTags(cleaned, "\n")), "\n") {
		l = strings.Join(strings.Fields(l), " ")
		if l == "" {
			continue
		}
		if m := tariffVersion.FindStringSubmatch(l); m != nil && s.Version == "" {
			s.Version = m[1]
		}
		if m := tariffInForce.FindStringSubmatch(l); m != nil && s.InForce == "" {
			s.InForce = m[1]
		}
	}

	rows := extractTableRows(cleaned)
	headerIdx := -1
	for i, row := range rows {
		if isTariffTableHeader(row.cells) {
			headerIdx = i
			break
		}
	}
	if headerIdx < 0 {
		return s, fmt.Errorf("no 5-column ruble tariff table header (version %q, date in force %q) — the page changed its form", s.Version, s.InForce)
	}
	tableID := rows[headerIdx].tableID
	for _, row := range rows[headerIdx+1:] {
		if !row.inContainer(tableID) {
			continue
		}
		if len(row.cells) != 5 {
			return s, fmt.Errorf("row %q: got %d cells, want 5 — the table changed its form", strings.Join(row.cells, " | "), len(row.cells))
		}
		name := row.cells[0]
		if name == "" {
			return s, fmt.Errorf("row with empty name (%q) — the table changed its form", strings.Join(row.cells, " | "))
		}
		m := tariffUnitPeriod.FindStringSubmatch(row.cells[1])
		if m == nil {
			return s, fmt.Errorf("row %q: unit/period is %q — the table changed its form", name, row.cells[1])
		}
		r := tariffRate{
			Name:       name,
			Unit:       m[1],
			Period:     m[2],
			WithVAT:    row.cells[2],
			WithoutVAT: row.cells[3],
		}
		vat := row.cells[4]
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
		errs = append(errs, fmt.Sprintf("%s: version %s in force %s, the snapshot has %s in force %s — update the pricing card and snapshot together", want.URL, got.Version, got.InForce, want.Version, want.InForce))
	}
	if fmt.Sprint(got.Rates) != fmt.Sprint(want.Rates) {
		errs = append(errs, fmt.Sprintf("%s: the rates differ\npage:     %v\nsnapshot: %v", want.URL, got.Rates, want.Rates))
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
	for _, path := range []string{pgTariffSnapshot, dnsTariffSnapshot} {
		t.Run(path, func(t *testing.T) { checkLiveTariff(t, loadTariffSnapshot(t, path)) })
	}
}

func checkLiveTariff(t *testing.T, want tariffSnapshot) {
	t.Helper()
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
	buildPageWithExtraRows := func(version, inForce string, rates []tariffRate, extraRows ...string) string {
		var b strings.Builder
		b.WriteString("<html><body><h1>Тарифы</h1><div>Версия " + version + "</div><p>Вступление в силу: " + inForce + "</p>")
		b.WriteString(`<div class="table">`)
		b.WriteString(`<div role="row"><div role="columnheader">Наименование работ, услуг</div><div role="columnheader">Единица / Период тарификации</div><div role="columnheader">Цена с НДС*, руб.</div><div role="columnheader">Цена, без НДС, руб.</div><div role="columnheader">НДС* (22%), руб.</div></div>`)
		for _, r := range rates {
			fmt.Fprintf(&b, `<div role="row"><div role="cell">%s</div><div role="cell">%s / %s</div><div role="cell">%s</div><div role="cell">%s</div><div role="cell">0,01</div></div>`,
				html.EscapeString(r.Name), r.Unit, r.Period, r.WithVAT, r.WithoutVAT)
		}
		for _, extra := range extraRows {
			b.WriteString(extra)
		}
		b.WriteString(`</div><p>Примечание</p><p>«*» — если применимо.</p><script>var x = 'шт. / час';</script></body></html>`)
		return b.String()
	}
	buildPage := func(version, inForce string, rates []tariffRate) string {
		return buildPageWithExtraRows(version, inForce, rates)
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
				name: "trailing_old_format_row_on_request",
				html: buildPageWithExtraRows(want.Version, want.InForce, want.Rates,
					`<div role="row"><div role="cell">6.</div><div role="cell">Резервное копирование Evolution Managed PostgreSQL</div><div role="cell">ГБ</div><div role="cell">час</div><div role="cell">по запросу</div><div role="cell">по запросу</div><div role="cell">0</div></div>`),
			},
			{
				name: "trailing_row_name_only",
				html: buildPageWithExtraRows(want.Version, want.InForce, want.Rates,
					`<div role="row"><div role="cell">Резервное копирование Evolution Managed PostgreSQL</div></div>`),
			},
			{
				name: "currency_changed_to_usd",
				html: strings.ReplaceAll(page, "руб.", "USD"),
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
				name: "extra_row_wrapped_in_div",
				html: buildPageWithExtraRows(want.Version, want.InForce, want.Rates,
					`<div><div role="row"><div role="cell">Резервное копирование Evolution Managed PostgreSQL</div><div role="cell">ГБ / час</div><div role="cell">0,05</div><div role="cell">0,04</div><div role="cell">0,01</div></div></div>`),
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
