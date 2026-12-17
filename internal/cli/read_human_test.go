// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// readForm are the keys of a read answer that are its form, not a value
// of the thing read: the human output drops them on purpose.
var readForm = map[string]string{
	// The marker is for a client of the JSON (--json, MCP); a person reads
	// the table, whose cells are sanitized (renderAnswer).
	"_untrusted": "the fields with text of the cloud, for a client of the JSON",
}

// readUnnamed are the values of a read answer (a card, a list) that the
// human output of the same call does not show — "tool path" with the class
// (as humanUnnamed) and why. The list only shrinks: the human output shows
// the value and the line goes. A line the human output shows now, or whose
// value the answer no longer has, fails the test. Closes by 1.10: what
// stays is an exception declared with a reason «Риск» accepted (plan 1.9,
// phase 0, И1).
var readUnnamed = map[string]struct{ class, why string }{}

// Release plan 1.9, phase 0, И1 («человек видит каждое поле карточки»):
// what the agent reads in a card or a list (--json, the same as MCP), the
// person at the terminal reads too — as С2 holds it for a preview
// (TestPreview_HumanShowsEveryValue). For the command of every read tool
// on the world of TestParity_JSONEqualsTool, in English — the language of
// the JSON (D6), whose texts a Russian output says in its own words: every
// value of the --json answer (a string or a number; true/false by
// the label of its field) is in the human output of the same call at a
// terminal 200 columns wide, or is in it in another form (shownAsWritten),
// or is the id of a thing the output names (namedBySibling), a form key
// (readForm) or a line of readUnnamed.
func TestRead_HumanShowsEveryValue(t *testing.T) {
	w, fake := withJSONWorld(t)
	cases, _, _ := jsonCases(t)
	t.Setenv("COLUMNS", "200")
	tools, seen, verified := map[string]bool{}, map[string]bool{}, map[string]bool{}
	seenIn := map[string]string{} // tool → its answer and human output, for a stale line
	var bad []string
	byClass := map[string]int{}
	lang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(lang)
	for _, c := range cases {
		if c.tool.Mutating || c.state != "" || textAnswer[c.tool.Name] != "" {
			continue
		}
		tools[c.tool.Name] = true
		// --yes: a read that asks first (secret_value) shows what it read.
		run := func(extra ...string) (int, string, string) {
			args := copyArgs(c.args)
			done := func() {}
			if c.setup != nil {
				e, d := c.setup(t, w)
				for k, v := range e {
					args[k] = v
				}
				done = d
			}
			line := c.line
			if line == nil {
				cmd := commandsByTool()[c.tool.Name]
				line = parityCommandOf(t, cmd.group, cmd.cmd, c.tool, args).tree
			}
			fake.reset()
			newProcess()
			code, out, errOut := runCLI(t, c.stdin, append(append([]string{"--yes"}, extra...), line...)...)
			done()
			forgetRun(w)
			return code, out, errOut
		}
		code, jsonOut, jsonErr := run("--json")
		jsonOut = readVolatile(jsonOut)
		var answer any
		if code != 0 || json.Unmarshal([]byte(jsonOut), &answer) != nil {
			bad = append(bad, fmt.Sprintf("%s: --json fails or is no JSON: exit %d, %s %s", c.path, code, clipLine(jsonOut), clipLine(jsonErr)))
			continue
		}
		code, out, errOut := run()
		if code != 0 {
			bad = append(bad, fmt.Sprintf("%s: the human output fails: exit %d, %s", c.path, code, clipLine(errOut)))
			continue
		}
		human := readVolatile(out) + readVolatile(errOut)
		// What a stale line of readUnnamed is checked against: when the
		// line is not seen, the answer and the human output say why — the
		// value gone from the answer (a probe of doctor cut by its time
		// limit on a slow runner, C(7) on #2218), or its text found in the
		// output (hypotheses, one run).
		seenIn[c.tool.Name] = clipLong(jsonOut) + " | human: " + clipLong(human)
		misses, named := readUnrendered(c.tool.Name, answer, human, out)
		for _, k := range named {
			verified[k] = true
		}
		for _, miss := range misses {
			key := c.tool.Name + " " + miss.path
			if d, ok := readUnnamed[key]; ok {
				if !seen[key] {
					byClass[d.class]++
				}
				seen[key] = true
				continue
			}
			bad = append(bad, fmt.Sprintf("%s = %s: in --json of %s, not in its human output — show it, or a line of readUnnamed with its class", key, clipLine(miss.value), c.path))
		}
	}
	for _, tl := range newRegistry().Tools() {
		if !tl.Mutating && tl.CLI.Verb != "" && textAnswer[tl.Name] == "" && !tools[tl.Name] {
			bad = append(bad, tl.Name+": a read tool with a command and no case in parityArgs")
		}
	}
	for key, d := range readUnnamed {
		switch {
		case verified[key] && !seen[key]:
			bad = append(bad, key+": in readUnnamed, but the human output names its thing (namedBySibling): remove the line")
		case !seen[key]:
			tool, _, _ := strings.Cut(key, " ")
			bad = append(bad, key+": in readUnnamed, but the human output shows it, or the answer has it no more: remove the line ("+seenIn[tool]+")")
		}
		switch d.class {
		case unnamedAccess, unnamedPrice, unnamedWork, unnamedNoise:
		default:
			bad = append(bad, fmt.Sprintf("%s: class %q", key, d.class))
		}
		if d.why == "" {
			bad = append(bad, key+": a line without why")
		}
	}
	t.Logf("read tools: %d; values the person does not see, by class: %v", len(tools), byClass)
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// shownInHumanForm verifies fields whose human output deliberately renders
// the exact JSON fact in a human-native format (units, symbols, durations,
// equivalent CLI commands, or markers) rather than the raw JSON value.
func shownInHumanForm(key, value, human, out string, answer any) bool {
	oneLine := strings.Join(strings.Fields(human), " ")
	switch key {
	case "metrics_history series.timestamps":
		// The JSON stores Unix milliseconds; the text prints each
		// sample in UTC, including the milliseconds.
		ms, err := strconv.ParseFloat(value, 64)
		if err == nil && ms == float64(int64(ms)) {
			stamp := time.UnixMilli(int64(ms)).UTC().Format("2006-01-02T15:04:05.000Z")
			return strings.Contains(out, "\n"+stamp+" ")
		}
	case "billing_consumption currency", "billing_finops currency":
		return value == "RUB" && strings.Contains(human, "₽")
	case "deploy_plan next":
		// Human CLI renders the equivalent CLI command instead of the MCP tool name.
		return strings.Contains(oneLine, "evo deploy apply <plan_id>")
	case "billing_finops runway_note":
		// The Runway card row states the same note after its label.
		note := strings.TrimPrefix(value, "runway ")
		return strings.Contains(oneLine, "Runway: "+note)
	case "billing_consumption vat.total":
		return strings.HasPrefix(value, "excluding VAT:") && hasLineWith(human, "Total:", "without VAT")
	case "billing_consumption vat.total_with_nds":
		return strings.HasPrefix(value, "including VAT:") && hasLineWith(human, "Total:", "with VAT")
	case "billing_consumption by_service.cost", "billing_finops by_service.cost":
		return billingServiceCostsMatch(answer, human, "cost")
	case "billing_consumption by_service.cost_with_nds", "billing_finops by_service.cost_with_nds":
		return billingServiceCostsMatch(answer, human, "cost_with_nds")
	case "billing_consumption vat.by_service", "billing_finops vat.by_service":
		if !strings.HasPrefix(value, "excluding VAT:") {
			return false
		}
		if answerHasItems(answer, "by_service") {
			return hasLineWith(human, "By service, sums with VAT", "sorted without VAT") &&
				(hasLineWith(human, "Service", "Without VAT") || hasLineWith(human, "Сервис", "Без НДС"))
		}
		return hasLineWith(human, "By service: no costs.")
	case "billing_consumption vat.by_service.cost_with_nds", "billing_finops vat.by_service.cost_with_nds":
		if !strings.HasPrefix(value, "including VAT:") {
			return false
		}
		if answerHasItems(answer, "by_service") {
			return hasLineWith(human, "By service, sums with VAT") &&
				(hasLineWith(human, "Service", "With VAT") || hasLineWith(human, "Сервис", "С НДС"))
		}
		return hasLineWith(human, "By service: no costs.")
	case "billing_finops vat.total_cost":
		return strings.HasPrefix(value, "excluding VAT:") && hasLineWith(human, "Costs of the period:", "without VAT")
	case "billing_finops vat.total_cost_with_nds":
		return strings.HasPrefix(value, "including VAT:") && hasLineWith(human, "Costs of the period:", "with VAT")
	case "billing_finops vat.daily_burn_with_nds":
		return strings.HasPrefix(value, "including VAT:") && hasLineWith(human, "Per day:", "with VAT")
	case "billing_finops vat.anomalies.now_with_nds":
		if !strings.HasPrefix(value, "including VAT:") {
			return false
		}
		if answerHasItems(answer, "anomalies") {
			return hasLineWith(human, "Growth against ", "sums with VAT", "growth without VAT")
		}
		return hasLineWith(human, "Growth against ", ": none.")
	case "billing_finops vat.anomalies.prev_with_nds":
		if !strings.HasPrefix(value, "including VAT:") {
			return false
		}
		if answerHasItems(answer, "anomalies") {
			return hasLineWith(human, "Growth against ", "sums with VAT")
		}
		return hasLineWith(human, "Growth against ", ": none.")
	case "doctor checks.http_status":
		// Reachability probes omit the raw status code without --verbose
		// because the API root answers 404 while proving reachability.
		code, err := strconv.Atoi(value)
		if err != nil || code < 100 || code >= 500 {
			return false
		}
		m, _ := answer.(map[string]any)
		checks, _ := m["checks"].([]any)
		if len(checks) == 0 {
			return false
		}
		matched := false
		for _, item := range checks {
			ch, _ := item.(map[string]any)
			st, ok := num(ch["http_status"])
			if !ok || int(st) != code {
				continue
			}
			name, _ := ch["name"].(string)
			if name == "" {
				return false
			}
			matched = true
			if !hasReachableLine(human, checkLabel(name)) {
				return false
			}
		}
		return matched
	case "image_get create.tool", "k8s_addon_versions deploy_with.tool", "k8s_addons addons.deploy_with.tool", "marketplace_list items.deploy.tool":
		// The JSON names the MCP tool; the CLI shows its equivalent command.
		if cmd, ok := commandsByTool()[value]; ok {
			return strings.Contains(human, "evo "+cmd.group.Name+" "+cmd.cmd.Verb)
		}
	case "image_get fields.role":
		switch value {
		case images.RoleKey:
			return strings.Contains(human, "evo: the SSH key")
		case images.RoleHostname:
			return strings.Contains(human, "evo: the VM name")
		case images.RoleLogin:
			return strings.Contains(human, "evo: the login")
		case images.RolePassword:
			return strings.Contains(human, "evo: a random password")
		}
	case "k8s_addon_versions billable":
		switch value {
		case "true":
			return (hasExactTrimmedLine(human, "Billable: yes") || hasExactTrimmedLine(human, "Платный: да")) &&
				!hasExactTrimmedLine(human, "Billable: no") && !hasExactTrimmedLine(human, "Платный: нет")
		case "false":
			return (hasExactTrimmedLine(human, "Billable: no") || hasExactTrimmedLine(human, "Платный: нет")) &&
				!hasExactTrimmedLine(human, "Billable: yes") && !hasExactTrimmedLine(human, "Платный: да")
		default:
			return false
		}
	case "k8s_addon_versions releases.has_schema":
		if value != "true" && value != "false" {
			return false
		}
		m, _ := answer.(map[string]any)
		releases, _ := m["releases"].([]any)
		if len(releases) == 0 {
			return false
		}
		rows, ok := parseReleaseTableRows(human)
		if !ok || len(rows) == 0 {
			return false
		}
		wantHasSchema := value == "true"
		matched := false
		for _, item := range releases {
			rel, _ := item.(map[string]any)
			hasSchema, ok := rel["has_schema"].(bool)
			if !ok || hasSchema != wantHasSchema {
				continue
			}
			ver, _ := rel["version"].(string)
			if ver == "" {
				return false
			}
			addonVer, _ := rel["addon_version"].(string)
			var schemaBytes int
			rawBytes, hasBytes := rel["schema_bytes"]
			if wantHasSchema && hasBytes {
				n, ok := num(rawBytes)
				if !ok || n < 0 || n != float64(int(n)) {
					return false
				}
				schemaBytes = int(n)
			}
			matched = true
			if !hasParsedReleaseSchemaRow(rows, ver, addonVer, wantHasSchema, schemaBytes, hasBytes) {
				return false
			}
		}
		return matched
	case "k8s_addon_versions releases.latest":
		if value != "true" && value != "false" {
			return false
		}
		m, _ := answer.(map[string]any)
		releases, _ := m["releases"].([]any)
		if len(releases) == 0 {
			return false
		}
		wantLatest := value == "true"
		rows := parseReleaseRows(human)
		matched := false
		for _, item := range releases {
			rel, _ := item.(map[string]any)
			isLatest, ok := rel["latest"].(bool)
			if !ok || isLatest != wantLatest {
				continue
			}
			ver, _ := rel["version"].(string)
			if ver == "" {
				return false
			}
			addonVer, _ := rel["addon_version"].(string)
			matched = true
			if wantLatest {
				if !hasParsedReleaseRow(rows, ver, addonVer, true) || hasParsedReleaseRow(rows, ver, addonVer, false) {
					return false
				}
			} else {
				if hasParsedReleaseRow(rows, ver, addonVer, true) || !hasParsedReleaseRow(rows, ver, addonVer, false) {
					return false
				}
			}
		}
		if !matched {
			return false
		}
		if latest, _ := m["latest"].(string); latest == "" {
			return strings.Contains(human, "No version to install")
		}
		return true
	case "status cloud_checked":
		if !strings.Contains(human, "In the cloud") {
			return false
		}
		if value == "false" {
			return strings.Contains(human, "not checked")
		}
		return !strings.Contains(human, "not checked")
	case "whoami token_ttl_seconds":
		sec, err := strconv.ParseFloat(value, 64)
		if err == nil && sec == float64(int64(sec)) {
			want := (time.Duration(int64(sec)) * time.Second).Truncate(time.Minute).String() + " left"
			return strings.Contains(human, want)
		}
	}
	return false
}

var reachableWord = regexp.MustCompile(`\breachable\b`)

func hasExactTrimmedLine(text, want string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(ansiCSI.ReplaceAllString(line, "")) == want {
			return true
		}
	}
	return false
}

type billingServiceTableRow struct {
	service    string
	withVAT    string
	withoutVAT string
}

// parseBillingServiceTableRows extracts rows from printServices's table using
// the aligned header column offsets (Service / With VAT / Without VAT, or
// Russian equivalents), binding both sums to each service's own row.
func parseBillingServiceTableRows(text string) ([]billingServiceTableRow, bool) {
	lines := strings.Split(text, "\n")
	headerIdx, withCol, withoutCol := -1, -1, -1
	for i, raw := range lines {
		line := ansiCSI.ReplaceAllString(raw, "")
		for _, hdr := range []struct{ svc, with, without string }{
			{"Service", "With VAT", "Without VAT"},
			{"Сервис", "С НДС", "Без НДС"},
		} {
			if !strings.HasPrefix(line, hdr.svc+" ") {
				continue
			}
			wb := strings.Index(line, hdr.with)
			if wb <= len(hdr.svc) || strings.TrimSpace(line[len(hdr.svc):wb]) != "" {
				continue
			}
			rest := line[wb+len(hdr.with):]
			wob := strings.Index(rest, hdr.without)
			if wob <= 0 {
				continue
			}
			woStart := wb + len(hdr.with) + wob
			if strings.TrimSpace(line[wb+len(hdr.with):woStart]) != "" || strings.TrimSpace(line[woStart+len(hdr.without):]) != "" {
				continue
			}
			headerIdx = i
			withCol = utf8.RuneCountInString(line[:wb])
			withoutCol = utf8.RuneCountInString(line[:woStart])
			break
		}
		if headerIdx >= 0 {
			break
		}
	}
	if headerIdx < 0 {
		return nil, false
	}
	var rows []billingServiceTableRow
	for _, raw := range lines[headerIdx+1:] {
		line := ansiCSI.ReplaceAllString(raw, "")
		if strings.TrimSpace(line) == "" ||
			strings.HasPrefix(line, "Note:") ||
			strings.HasPrefix(line, "Примечание:") ||
			strings.HasPrefix(line, "Growth against ") ||
			strings.HasPrefix(line, "Рост к ") {
			break
		}
		runes := []rune(line)
		if len(runes) <= withoutCol || runes[withCol-1] != ' ' || runes[withoutCol-1] != ' ' {
			break
		}
		svc := strings.TrimSpace(string(runes[:withCol]))
		if svc == "" {
			continue
		}
		rows = append(rows, billingServiceTableRow{
			service:    svc,
			withVAT:    strings.TrimSpace(string(runes[withCol:withoutCol])),
			withoutVAT: strings.TrimSpace(string(runes[withoutCol:])),
		})
	}
	return rows, true
}

func rubWithSep(v float64, sep string) string {
	switch {
	case math.IsNaN(v) || math.IsInf(v, 0):
		if sep == " " {
			return "н/д"
		}
		return "n/a"
	case v > 0 && v < 1:
		return "< 1 ₽"
	case v < 0 && v > -1:
		return "> -1 ₽"
	}
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	digits := strconv.FormatFloat(math.Round(v), 'f', 0, 64)
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(d)
	}
	return sign + b.String() + " ₽"
}

func matchesRubCell(cell string, amount float64) bool {
	return cell == rubWithSep(amount, ",") || cell == rubWithSep(amount, " ")
}

func billingServiceCostsMatch(answer any, human, field string) bool {
	m, ok := answer.(map[string]any)
	if !ok {
		return false
	}
	items, ok := m["by_service"].([]any)
	if !ok || len(items) == 0 {
		return false
	}
	rows, ok := parseBillingServiceTableRows(human)
	if !ok || len(rows) != len(items) {
		return false
	}
	for i, item := range items {
		svcObj, ok := item.(map[string]any)
		if !ok {
			return false
		}
		name, _ := svcObj["service"].(string)
		amount, ok := num(svcObj[field])
		if name == "" || !ok {
			return false
		}
		wantSvc := strings.TrimSpace(output.SanitizeCell(name))
		if rows[i].service != wantSvc {
			return false
		}
		cell := rows[i].withoutVAT
		if field == "cost_with_nds" {
			cell = rows[i].withVAT
		}
		if !matchesRubCell(cell, amount) {
			return false
		}
	}
	return true
}

func billingServiceLeaves(answer any) []humanMiss {
	m, ok := answer.(map[string]any)
	if !ok {
		return nil
	}
	items, ok := m["by_service"].([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	var out []humanMiss
	for _, field := range []string{"cost", "cost_with_nds"} {
		for _, item := range items {
			svcObj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if v, exists := svcObj[field]; exists && v != nil {
				out = append(out, humanMiss{path: "by_service." + field, value: fmt.Sprint(v)})
				break
			}
		}
	}
	return out
}

func hasLineWith(text string, parts ...string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		ok := true
		for _, p := range parts {
			if !strings.Contains(line, p) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func hasReachableLine(text, checkName string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, checkName) && reachableWord.MatchString(line) {
			return true
		}
	}
	return false
}

func answerHasItems(answer any, field string) bool {
	m, _ := answer.(map[string]any)
	items, _ := m[field].([]any)
	return len(items) > 0
}

type releaseTableRow struct {
	version      string
	addonVersion string
	starred      bool
	schema       string
	hasSchemaCol bool
}

var (
	ansiCSI        = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	schemaSizeCell = regexp.MustCompile(`^\d+ (?:B|KB|Б|КБ)$`)
)

func splitVersionCell(cell string) (ver string, starred bool) {
	cell = strings.TrimSpace(cell)
	if strings.HasSuffix(cell, " *") {
		return strings.TrimSpace(strings.TrimSuffix(cell, " *")), true
	}
	return cell, false
}

func startsWithSupportMode(rest []string) bool {
	if len(rest) == 0 {
		return true
	}
	joined := strings.Join(rest, " ")
	for _, mode := range []string{
		"active", "experimental", "end of support", "end of life", "inactive", "—",
		"активная", "экспериментальная", "поддержка завершается", "снята с поддержки", "неактивная",
	} {
		if joined == mode || strings.HasPrefix(joined, mode+" ") {
			return true
		}
	}
	return false
}

// parseReleaseTableRows extracts rows from a renderAddonVersions table using
// the aligned header column offsets (VERSION / ADDON VERSION / SUPPORT and
// SETTINGS SCHEMA, or Russian equivalents), so an empty ADDON VERSION cell is
// distinguished from a non-empty build on another row of the same version and
// each row's SETTINGS SCHEMA cell is bound to its own row.
func parseReleaseTableRows(text string) ([]releaseTableRow, bool) {
	lines := strings.Split(text, "\n")
	headerIdx, addonCol, supportCol, schemaCol := -1, -1, -1, -1
	for i, raw := range lines {
		line := ansiCSI.ReplaceAllString(raw, "")
		for _, hdr := range []struct{ ver, addon, support, schema string }{
			{"VERSION", "ADDON VERSION", "SUPPORT", "SETTINGS SCHEMA"},
			{"ВЕРСИЯ", "ВЕРСИЯ ПЛАГИНА", "ПОДДЕРЖКА", "СХЕМА НАСТРОЕК"},
		} {
			if !strings.HasPrefix(line, hdr.ver+" ") {
				continue
			}
			ab := strings.Index(line, hdr.addon)
			sb := strings.Index(line, hdr.support)
			if ab <= len(hdr.ver) || sb <= ab+len(hdr.addon) {
				continue
			}
			if strings.TrimSpace(line[len(hdr.ver):ab]) != "" || strings.TrimSpace(line[ab+len(hdr.addon):sb]) != "" {
				continue
			}
			headerIdx = i
			addonCol = utf8.RuneCountInString(line[:ab])
			supportCol = utf8.RuneCountInString(line[:sb])
			rest := line[sb+len(hdr.support):]
			if shb := strings.Index(rest, hdr.schema); shb > 0 {
				shStart := sb + len(hdr.support) + shb
				if line[shStart-1] == ' ' && strings.TrimSpace(line[shStart+len(hdr.schema):]) == "" {
					schemaCol = utf8.RuneCountInString(line[:shStart])
				}
			}
			break
		}
		if headerIdx >= 0 {
			break
		}
	}
	if headerIdx < 0 {
		return nil, false
	}
	var rows []releaseTableRow
	for _, raw := range lines[headerIdx+1:] {
		line := ansiCSI.ReplaceAllString(raw, "")
		if strings.TrimSpace(line) == "" ||
			strings.HasPrefix(line, "* ") ||
			strings.HasPrefix(line, "No version to install") ||
			strings.HasPrefix(line, "Устанавливать нечего") ||
			strings.HasPrefix(line, "KUBERNETES") {
			break
		}
		runes := []rune(line)
		if len(runes) <= supportCol {
			break
		}
		ver, starred := splitVersionCell(string(runes[:addonCol]))
		addonVer := strings.TrimSpace(string(runes[addonCol:supportCol]))
		if ver == "" {
			continue
		}
		schema := ""
		if schemaCol >= 0 && len(runes) > schemaCol && runes[schemaCol-1] == ' ' {
			schema = strings.TrimSpace(string(runes[schemaCol:]))
		}
		rows = append(rows, releaseTableRow{
			version:      ver,
			addonVersion: addonVer,
			starred:      starred,
			schema:       schema,
			hasSchemaCol: schemaCol >= 0,
		})
	}
	return rows, true
}

// parseReleaseRows parses release rows from either a full renderAddonVersions
// table or compact headerless lines used in unit tests.
func parseReleaseRows(text string) []releaseTableRow {
	if rows, ok := parseReleaseTableRows(text); ok {
		return rows
	}
	var rows []releaseTableRow
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Fields(ansiCSI.ReplaceAllString(line, ""))
		if len(fields) == 0 {
			continue
		}
		ver := fields[0]
		starred := len(fields) >= 2 && fields[1] == "*"
		idx := 1
		if starred {
			idx = 2
		}
		addonVer := ""
		if !startsWithSupportMode(fields[idx:]) {
			addonVer = fields[idx]
		}
		rows = append(rows, releaseTableRow{
			version:      ver,
			addonVersion: addonVer,
			starred:      starred,
		})
	}
	return rows
}

// hasParsedReleaseRow checks whether rows contain a release table row for the
// exact (version, addonVersion) pair, with or without the "*" latest marker.
func hasParsedReleaseRow(rows []releaseTableRow, ver, addonVer string, starred bool) bool {
	wantVer := strings.TrimSpace(output.SanitizeCell(ver))
	wantAddonVer := strings.TrimSpace(output.SanitizeCell(addonVer))
	for _, r := range rows {
		if r.version == wantVer && r.addonVersion == wantAddonVer && r.starred == starred {
			return true
		}
	}
	return false
}

// matchesReleaseSchemaCell verifies that a release table row's SETTINGS SCHEMA
// cell matches hasSchema (and schemaBytes when provided in the JSON release).
func matchesReleaseSchemaCell(cell string, hasSchema bool, schemaBytes int, hasBytes bool) bool {
	if !hasSchema {
		return cell == "—"
	}
	if hasBytes {
		if schemaBytes < 1024 {
			return cell == fmt.Sprintf("%d B", schemaBytes) || cell == fmt.Sprintf("%d Б", schemaBytes)
		}
		kb := float64(schemaBytes) / 1024
		return cell == fmt.Sprintf("%.0f KB", kb) || cell == fmt.Sprintf("%.0f КБ", kb)
	}
	return schemaSizeCell.MatchString(cell)
}

// hasParsedReleaseSchemaRow checks whether every parsed release table row for
// the exact (version, addonVersion) pair has a SETTINGS SCHEMA column whose
// cell matches hasSchema (and schemaBytes when present), with at least one
// matching row found.
func hasParsedReleaseSchemaRow(rows []releaseTableRow, ver, addonVer string, hasSchema bool, schemaBytes int, hasBytes bool) bool {
	wantVer := strings.TrimSpace(output.SanitizeCell(ver))
	wantAddonVer := strings.TrimSpace(output.SanitizeCell(addonVer))
	found := false
	for _, r := range rows {
		if r.version != wantVer || r.addonVersion != wantAddonVer {
			continue
		}
		if !r.hasSchemaCol || !matchesReleaseSchemaCell(r.schema, hasSchema, schemaBytes, hasBytes) {
			return false
		}
		found = true
	}
	return found
}

// releaseBoolLeaves collects every distinct releases[].<field> boolean value
// of k8s_addon_versions without going through valueMisses's substring check or
// shownAsWritten, so words like "Latest", "Has Schema", "true", or "false"
// elsewhere in the card cannot bypass per-row column verification.
func releaseBoolLeaves(answer any, field string) []humanMiss {
	m, ok := answer.(map[string]any)
	if !ok {
		return nil
	}
	releases, ok := m["releases"].([]any)
	if !ok {
		return nil
	}
	var out []humanMiss
	seen := map[string]bool{}
	for _, item := range releases {
		rel, ok := item.(map[string]any)
		if !ok {
			continue
		}
		flag, ok := rel[field].(bool)
		if !ok {
			continue
		}
		v := strconv.FormatBool(flag)
		if !seen[v] {
			seen[v] = true
			out = append(out, humanMiss{path: "releases." + field, value: v})
		}
	}
	return out
}

// vatLeaves collects every scalar leaf under answer["vat"] (as "vat.<key>"),
// without applying substring matching against human output. Every VAT field
// must be explicitly verified against its row/section in shownInHumanForm.
func vatLeaves(answer any) []humanMiss {
	m, ok := answer.(map[string]any)
	if !ok {
		return nil
	}
	vat, ok := m["vat"]
	if !ok {
		return nil
	}
	var out []humanMiss
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k], path+"."+k)
			}
		case []any:
			for _, e := range x {
				walk(e, path)
			}
		case nil:
		default:
			if s := fmt.Sprint(x); s != "" {
				out = append(out, humanMiss{path: path, value: s})
			}
		}
	}
	walk(vat, "vat")
	return out
}

// readUnrendered returns the JSON values of a read tool answer that are not
// shown in its human output. VAT metadata leaves (vat.*), billing by_service
// sums (by_service.cost / by_service.cost_with_nds), and k8s_addon_versions
// billable / releases.latest / releases.has_schema flags bypass substring
// matching and are accepted only when shownInHumanForm verifies their exact
// key and row/section in the human output.
func readUnrendered(tool string, answer any, human, out string) (misses []humanMiss, named []string) {
	for _, miss := range valueMisses(answer, human, readForm) {
		if strings.HasPrefix(miss.path, "vat.") {
			continue
		}
		if (tool == "billing_consumption" || tool == "billing_finops") &&
			(miss.path == "by_service.cost" || miss.path == "by_service.cost_with_nds") {
			continue
		}
		if tool == "k8s_addon_versions" &&
			(miss.path == "billable" || miss.path == "releases.latest" || miss.path == "releases.has_schema") {
			continue
		}
		key := tool + " " + miss.path
		if shownAsWritten(miss.value, human) {
			continue
		}
		if shownInHumanForm(key, miss.value, human, out, answer) {
			continue
		}
		if namedBySibling(answer, miss.path, miss.value, human) {
			named = append(named, key)
			continue
		}
		misses = append(misses, miss)
	}
	for _, leaf := range vatLeaves(answer) {
		key := tool + " " + leaf.path
		if shownInHumanForm(key, leaf.value, human, out, answer) {
			continue
		}
		misses = append(misses, leaf)
	}
	if tool == "billing_consumption" || tool == "billing_finops" {
		for _, leaf := range billingServiceLeaves(answer) {
			key := tool + " " + leaf.path
			if shownInHumanForm(key, leaf.value, human, out, answer) {
				continue
			}
			misses = append(misses, leaf)
		}
	}
	if tool == "k8s_addon_versions" {
		if m, ok := answer.(map[string]any); ok {
			if b, ok := m["billable"].(bool); ok {
				leaf := humanMiss{path: "billable", value: strconv.FormatBool(b)}
				if !shownInHumanForm(tool+" "+leaf.path, leaf.value, human, out, answer) {
					misses = append(misses, leaf)
				}
			}
		}
		for _, field := range []string{"latest", "has_schema"} {
			for _, leaf := range releaseBoolLeaves(answer, field) {
				key := tool + " " + leaf.path
				if shownInHumanForm(key, leaf.value, human, out, answer) {
					continue
				}
				misses = append(misses, leaf)
			}
		}
	}
	return misses, named
}

// A value is never «shown» by the digits of a temporary directory of the
// test.
func TestRead_VolatileHidesTheTestDir(t *testing.T) {
	human := readVolatile("warn config dir /tmp/TestRead_HumanShowsEveryValue3020022521/001 has mode 0755")
	if shownAsWritten("200", human) {
		t.Errorf("200 read as shown in %q", human)
	}
	if !shownAsWritten("0755", human) {
		t.Errorf("the rest of the line is lost: %q", human)
	}
	// On Windows the answer holds the path in JSON (\\ between the parts)
	// and the human output as it is (\): both read as the same <dir>.
	path := `C:\Users\RUNNER~1\AppData\Local\Temp\TestRead_HumanShowsEveryValue3020022521\001\helm.bat`
	inJSON, _ := json.Marshal(path)
	var answer string
	if err := json.Unmarshal([]byte(readVolatile(string(inJSON))), &answer); err != nil {
		t.Fatal(err)
	}
	if got := readVolatile(path); got != answer || !strings.HasPrefix(got, "<dir>") {
		t.Errorf("the human output reads as %q, the answer as %q: the same path", got, answer)
	}
}

// clipLong is s on one line, cut to what a log of CI shows in full.
func clipLong(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 4000 {
		return s[:4000] + "…"
	}
	return s
}

// readVolatile reads as one what two calls of the same read differ in
// (humanVolatile: the plan, the stack job, a time of the call, how long a
// probe of doctor took), and a time the way the human output writes it
// (2026-01-01 01:00:00 UTC) as a time of the JSON: a time is shown when the
// output has a time in its place, whatever its form.
func readVolatile(s string) string {
	// A temporary directory of the test (testDir): the human output of
	// doctor names its files, and its random digits held 200 on 1 run in
	// 12 — the http_status of a probe read as shown (C(7) on #2218, A(7) on
	// #2262).
	return testDir.ReplaceAllString(humanTime.ReplaceAllString(humanVolatile(s), "<time>"), "<dir>")
}

var humanTime = regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d(:\d\d)?( UTC)?`)

// shownAsWritten reports whether the human output shows value in the form
// a person reads it: a text on one line (a cell puts a text of several
// lines on one), a number with its thousands grouped (1,000 or 1 000), a
// word of an enum in lower case with spaces (END_OF_SUPPORT — «end of
// support») and a date as its day and month (19.10).
func shownAsWritten(value, human string) bool {
	oneLine := strings.Join(strings.Fields(human), " ")
	if strings.Contains(oneLine, strings.Join(strings.Fields(value), " ")) {
		return true
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && n == float64(int64(n)) && (n >= 1000 || n <= -1000) {
		for _, sep := range []string{",", " ", "\u00a0", "\u202f"} {
			if strings.Contains(human, groupThousands(int64(n), sep)) {
				return true
			}
		}
	}
	if enumWord.MatchString(value) && strings.Contains(strings.ToLower(oneLine), strings.ToLower(strings.ReplaceAll(value, "_", " "))) {
		return true
	}
	if d, err := time.Parse(time.DateOnly, value); err == nil {
		return strings.Contains(human, d.Format("02.01"))
	}
	return false
}

// enumWord is a value of an enum the cloud names in capitals.
var enumWord = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)+$|^[A-Z]{3,}$`)

// groupThousands writes n with its thousands apart: 1000 — «1,000».
func groupThousands(n int64, sep string) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func TestShownInHumanForm(t *testing.T) {
	doctorOK := map[string]any{"checks": []any{
		map[string]any{"name": "IAM", "http_status": float64(200)},
		map[string]any{"name": "Compute", "http_status": float64(404)},
	}}
	releasesAnswer := map[string]any{
		"latest": "v1.14.0",
		"releases": []any{
			map[string]any{"version": "v1.14.0", "latest": true},
			map[string]any{"version": "v1.13.0", "latest": false},
		},
	}
	twoBuildsAnswer := map[string]any{
		"latest": "v1.9.0",
		"releases": []any{
			map[string]any{"version": "v1.9.0", "addon_version": "2", "latest": true},
			map[string]any{"version": "v1.9.0", "addon_version": "1", "latest": false},
		},
	}
	twoBuildsEmptyAnswer := map[string]any{
		"latest": "v1.9.0",
		"releases": []any{
			map[string]any{"version": "v1.9.0", "addon_version": "2", "latest": true},
			map[string]any{"version": "v1.9.0", "addon_version": "", "latest": false},
		},
	}
	schemaReleasesAnswer := map[string]any{
		"releases": []any{
			map[string]any{"version": "v1.14.0", "addon_version": "1.1.0", "has_schema": true, "schema_bytes": float64(62)},
			map[string]any{"version": "v1.13.0", "addon_version": "1.0.0", "has_schema": false, "schema_bytes": float64(0)},
		},
	}
	schemaKBReleasesAnswer := map[string]any{
		"releases": []any{
			map[string]any{"version": "v1.14.0", "addon_version": "1.1.0", "has_schema": true, "schema_bytes": float64(2048)},
			map[string]any{"version": "v1.13.0", "addon_version": "1.0.0", "has_schema": false, "schema_bytes": float64(0)},
		},
	}
	schemaNoBytesAnswer := map[string]any{
		"releases": []any{
			map[string]any{"version": "v1.14.0", "addon_version": "1.1.0", "has_schema": true},
			map[string]any{"version": "v1.13.0", "addon_version": "1.0.0", "has_schema": false},
		},
	}
	schemaTable := strings.Join([]string{
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  62 B",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	schemaTableKB := strings.Join([]string{
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  2 KB",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	schemaTableRU := strings.Join([]string{
		"ВЕРСИЯ     ВЕРСИЯ ПЛАГИНА  ПОДДЕРЖКА              KUBERNETES  УЗЛОВ  NAMESPACE     СХЕМА НАСТРОЕК",
		"v1.14.0 *  1.1.0           активная               >=1.26.0-0  1      cert-manager  62 Б",
		"v1.13.0    1.0.0           поддержка завершается  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	schemaTableSwapped := strings.Join([]string{
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  —",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  62 B",
	}, "\n")
	schemaTableWrongBytes := strings.Join([]string{
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  99 B",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	schemaTableOutsideColumn := strings.Join([]string{
		"cert-manager — Addon 62 B / 2 KB",
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  —",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	schemaTableNonSizeText := strings.Join([]string{
		"VERSION    ADDON VERSION  SUPPORT         KUBERNETES  NODES  NAMESPACE     SETTINGS SCHEMA",
		"v1.14.0 *  1.1.0          active          >=1.26.0-0  1      cert-manager  plan B",
		"v1.13.0    1.0.0          end of support  >=1.25.0-0  —      cert-manager  —",
	}, "\n")
	byServicePresent := map[string]any{"by_service": []any{map[string]any{"service": "one"}}}
	anomaliesPresent := map[string]any{"anomalies": []any{map[string]any{"service": "Compute"}}}
	for _, c := range []struct {
		name, key, value, human, out string
		answer                       any
		want                         bool
	}{
		{"currency rub", "billing_consumption currency", "RUB", "Total: 1,000 ₽", "", nil, true},
		{"currency rub missing sign", "billing_consumption currency", "RUB", "Total: 1,000", "", nil, false},
		{"currency non-rub", "billing_finops currency", "USD", "Total: 1,000 ₽", "", nil, false},
		{"vat incl on right row", "billing_finops vat.total_cost_with_nds", "including VAT: sum of amount_nds", "Costs of the period: 10 ₽ with VAT · 8 ₽ without VAT", "", nil, true},
		{"vat incl on other row does not count", "billing_finops vat.daily_burn_with_nds", "including VAT: total_cost_with_nds per day", "Costs of the period: 10 ₽ with VAT\nPer day: 1 ₽", "", nil, false},
		{"vat excl on right row", "billing_consumption vat.total", "excluding VAT: sum of amount", "Total: 10 ₽ with VAT · 8 ₽ without VAT", "", nil, true},
		{"vat mismatch", "billing_consumption vat.total", "excluding VAT: sum of amount", "Total: 10 ₽ with VAT", "", nil, false},
		{"vat by_service both bases", "billing_consumption vat.by_service", "excluding VAT: amount", "By service, sums with VAT and without VAT, sorted without VAT:\nService  With VAT  Without VAT\none      990 ₽     825 ₽", "", byServicePresent, true},
		{"vat by_service missing without VAT basis", "billing_consumption vat.by_service", "excluding VAT: amount", "By service, sums with VAT:\nService  With VAT\none      990 ₽", "", byServicePresent, false},
		{"addon billable true en", "k8s_addon_versions billable", "true", "gpu-operator — GPU Operator\nBillable: yes\n", "", nil, true},
		{"addon billable true inverted en", "k8s_addon_versions billable", "true", "gpu-operator — GPU Operator\nBillable: no\n", "", nil, false},
		{"addon billable false ru", "k8s_addon_versions billable", "false", "cert-manager — Cert Manager\nПлатный: нет\n", "", nil, true},
		{"addon billable false inverted ru", "k8s_addon_versions billable", "false", "cert-manager — Cert Manager\nПлатный: да\n", "", nil, false},
		{"vat anomalies both bases", "billing_finops vat.anomalies.now_with_nds", "including VAT: amount_nds; the growth is found by the sums excluding VAT", "Growth against 01.09–30.09, sums with VAT (growth without VAT):", "", anomaliesPresent, true},
		{"vat anomalies missing growth basis", "billing_finops vat.anomalies.now_with_nds", "including VAT: amount_nds; the growth is found by the sums excluding VAT", "Growth against 01.09–30.09, sums with VAT:", "", anomaliesPresent, false},
		{"vat unknown key refused", "billing_finops vat.credit_adjustment", "including VAT: manual adjustment 73c6da to next invoice", "Costs of the period: 10 ₽ with VAT · 8 ₽ without VAT", "", nil, false},
		{"vat unknown short matching text refused", "billing_finops vat.invoice_fees_basis", "with VAT", "Costs of the period: 10 ₽ with VAT · 8 ₽ without VAT", "", nil, false},
		{"vat consumption unknown key refused", "billing_consumption vat.credit_adjustment", "excluding VAT: manual adjustment", "Total: 10 ₽ with VAT · 8 ₽ without VAT", "", nil, false},
		{"runway note", "billing_finops runway_note", "runway not computed: the balance is the agreement's", "Runway:   not computed: the balance is the agreement's", "", nil, true},
		{"doctor http_status", "doctor checks.http_status", "200", "ok  IAM  iam.api.cloud.ru reachable (5ms)\nok  Compute  compute.api.cloud.ru reachable (5ms)", "", doctorOK, true},
		{"doctor http_status unreachable does not match", "doctor checks.http_status", "200", "fail  IAM  iam.api.cloud.ru unreachable (timeout)", "", doctorOK, false},
		{"doctor http_status other check reachable does not match", "doctor checks.http_status", "200", "fail  IAM  timeout\nok  Compute  compute.api.cloud.ru reachable (5ms)", "", doctorOK, false},
		{"tool to cli", "image_get create.tool", "provision", "  evo vm create <vm-name> --image Ubuntu", "", nil, true},
		{"tool to cli wrong cmd", "k8s_addons addons.deploy_with.tool", "k8s_add_addon", "evo vm create", "", nil, false},
		{"image role", "image_get fields.role", images.RoleKey, "evo: the SSH key", "", nil, true},
		{"image role mismatch", "image_get fields.role", images.RoleKey, "evo: the login", "", nil, false},
		{"has_schema true", "k8s_addon_versions releases.has_schema", "true", schemaTable, "", schemaReleasesAnswer, true},
		{"has_schema false", "k8s_addon_versions releases.has_schema", "false", schemaTable, "", schemaReleasesAnswer, true},
		{"has_schema true kb", "k8s_addon_versions releases.has_schema", "true", schemaTableKB, "", schemaKBReleasesAnswer, true},
		{"has_schema true ru", "k8s_addon_versions releases.has_schema", "true", schemaTableRU, "", schemaReleasesAnswer, true},
		{"has_schema false ru", "k8s_addon_versions releases.has_schema", "false", schemaTableRU, "", schemaReleasesAnswer, true},
		{"has_schema true without schema_bytes", "k8s_addon_versions releases.has_schema", "true", schemaTable, "", schemaNoBytesAnswer, true},
		{"has_schema true without schema_bytes rejects non-size text", "k8s_addon_versions releases.has_schema", "true", schemaTableNonSizeText, "", schemaNoBytesAnswer, false},
		{"has_schema true rejects floating text without table", "k8s_addon_versions releases.has_schema", "true", "SETTINGS SCHEMA\n62 B", "", schemaReleasesAnswer, false},
		{"has_schema false rejects floating text without table", "k8s_addon_versions releases.has_schema", "false", "SETTINGS SCHEMA\n—", "", schemaReleasesAnswer, false},
		{"has_schema true rejects size outside SETTINGS SCHEMA column", "k8s_addon_versions releases.has_schema", "true", schemaTableOutsideColumn, "", schemaReleasesAnswer, false},
		{"has_schema true rejects swapped row", "k8s_addon_versions releases.has_schema", "true", schemaTableSwapped, "", schemaReleasesAnswer, false},
		{"has_schema false rejects swapped row despite dash in NODES", "k8s_addon_versions releases.has_schema", "false", schemaTableSwapped, "", schemaReleasesAnswer, false},
		{"has_schema true rejects wrong schema_bytes", "k8s_addon_versions releases.has_schema", "true", schemaTableWrongBytes, "", schemaReleasesAnswer, false},
		{"releases latest true", "k8s_addon_versions releases.latest", "true", "v1.14.0 *\nv1.13.0", "", releasesAnswer, true},
		{"releases latest false", "k8s_addon_versions releases.latest", "false", "v1.14.0 *\nv1.13.0", "", releasesAnswer, true},
		{"releases latest wrong star", "k8s_addon_versions releases.latest", "false", "v1.14.0 *\nv1.13.0 *", "", releasesAnswer, false},
		{"releases latest missing star", "k8s_addon_versions releases.latest", "true", "v1.14.0\nv1.13.0", "", releasesAnswer, false},
		{"releases latest two builds same version true", "k8s_addon_versions releases.latest", "true", "v1.9.0 *  2  active\nv1.9.0    1  active", "", twoBuildsAnswer, true},
		{"releases latest two builds same version false", "k8s_addon_versions releases.latest", "false", "v1.9.0 *  2  active\nv1.9.0    1  active", "", twoBuildsAnswer, true},
		{"releases latest two builds star on wrong build true", "k8s_addon_versions releases.latest", "true", "v1.9.0    2  active\nv1.9.0 *  1  active", "", twoBuildsAnswer, false},
		{"releases latest two builds star on wrong build false", "k8s_addon_versions releases.latest", "false", "v1.9.0    2  active\nv1.9.0 *  1  active", "", twoBuildsAnswer, false},
		{"releases latest two builds star on both false", "k8s_addon_versions releases.latest", "false", "v1.9.0 *  2  active\nv1.9.0 *  1  active", "", twoBuildsAnswer, false},
		{"releases latest two builds empty addon_version true", "k8s_addon_versions releases.latest", "true", "v1.9.0 *  2  active\nv1.9.0       active", "", twoBuildsEmptyAnswer, true},
		{"releases latest two builds empty addon_version false", "k8s_addon_versions releases.latest", "false", "v1.9.0 *  2  active\nv1.9.0       active", "", twoBuildsEmptyAnswer, true},
		{"releases latest two builds empty addon_version star on empty true", "k8s_addon_versions releases.latest", "true", "v1.9.0    2  active\nv1.9.0 *     active", "", twoBuildsEmptyAnswer, false},
		{"releases latest two builds empty addon_version star on empty false", "k8s_addon_versions releases.latest", "false", "v1.9.0    2  active\nv1.9.0 *     active", "", twoBuildsEmptyAnswer, false},
		{"status cloud_checked true", "status cloud_checked", "true", "In the cloud  running", "", nil, true},
		{"status cloud_checked false", "status cloud_checked", "false", "In the cloud  not checked: timeout", "", nil, true},
		{"status cloud_checked mismatch", "status cloud_checked", "true", "In the cloud  not checked: timeout", "", nil, false},
		{"whoami ttl", "whoami token_ttl_seconds", "3600", "Token: valid until ... (1h0m0s left, cached)", "", nil, true},
		{"whoami ttl mismatch", "whoami token_ttl_seconds", "3600", "Token: valid until ... (30m0s left, cached)", "", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := shownInHumanForm(c.key, c.value, c.human, c.out, c.answer); got != c.want {
				t.Errorf("shownInHumanForm(%q, %q) = %v, want %v", c.key, c.value, got, c.want)
			}
		})
	}
}

// Regression test: an unrendered VAT field added to billing_finops or
// billing_consumption must be flagged as missing by the completeness pipeline,
// even when its value (e.g. "with VAT") already appears elsewhere in the report.
func TestRead_HumanShowsEveryValue_UnrenderedVATKeyFails(t *testing.T) {
	lang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(lang)

	var answer map[string]any
	if err := json.Unmarshal([]byte(finopsAnswer), &answer); err != nil {
		t.Fatal(err)
	}
	answer["vat"] = map[string]any{
		"total_cost":               "excluding VAT: sum of amount",
		"by_service":               "excluding VAT: amount",
		"total_cost_with_nds":      "including VAT: sum of amount_nds",
		"daily_burn_with_nds":      "including VAT: total_cost_with_nds per day",
		"by_service.cost_with_nds": "including VAT: amount_nds",
		"anomalies.now_with_nds":   "including VAT: amount_nds; the growth is found by the sums excluding VAT",
		"anomalies.prev_with_nds":  "including VAT: amount_nds of the previous period",
		"credit_adjustment":        "including VAT: manual adjustment 73c6da to next invoice",
		"invoice_fees_basis":       "with VAT",
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	p := output.NewWithWriter(&buf, output.ModePlain, false)
	if err := renderBillingFinops(p, &buf, string(raw)); err != nil {
		t.Fatal(err)
	}
	human := buf.String()
	if !strings.Contains(human, "sums with VAT (growth without VAT)") {
		t.Fatalf("finops anomalies header must show both VAT bases, got:\n%s", human)
	}
	if !strings.Contains(human, "By service, sums with VAT and without VAT, sorted without VAT") {
		t.Fatalf("finops by_service header must show both VAT bases, got:\n%s", human)
	}
	misses, _ := readUnrendered("billing_finops", answer, human, human)
	missed := map[string]bool{}
	for _, m := range misses {
		missed["billing_finops "+m.path] = true
	}
	for _, want := range []string{"billing_finops vat.credit_adjustment", "billing_finops vat.invoice_fees_basis"} {
		if !missed[want] {
			t.Fatalf("unrendered VAT key %s was falsely accepted; misses=%v", want, misses)
		}
	}

	// Single-service billing_consumption without truncation: both bases are
	// shown in the By service header, and stripping "sorted without VAT"
	// causes vat.by_service to fail.
	consJSON := `{"period":{"start":"2026-10-01","end":"2026-10-21"},"currency":"RUB",` +
		`"total":825,"total_with_nds":990,"records":1,"scope":"project","project_id":"p-1",` +
		`"by_service":[{"service":"one","cost":825,"cost_with_nds":990}],` +
		`"vat":{"total":"excluding VAT: sum of amount","total_with_nds":"including VAT: sum of amount_nds",` +
		`"by_service":"excluding VAT: amount","by_service.cost_with_nds":"including VAT: amount_nds"}}`
	var consAns map[string]any
	if err := json.Unmarshal([]byte(consJSON), &consAns); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	p = output.NewWithWriter(&buf, output.ModePlain, false)
	if err := renderBillingConsumption(p, &buf, consJSON); err != nil {
		t.Fatal(err)
	}
	consHuman := buf.String()
	consMisses, _ := readUnrendered("billing_consumption", consAns, consHuman, consHuman)
	for _, m := range consMisses {
		if strings.HasPrefix(m.path, "vat.") {
			t.Fatalf("unexpected VAT miss on valid billing_consumption render: %v\n%s", m, consHuman)
		}
	}
	stripped := strings.ReplaceAll(consHuman, ", sorted without VAT", "")
	strippedMisses, _ := readUnrendered("billing_consumption", consAns, stripped, stripped)
	foundBySvc := false
	for _, m := range strippedMisses {
		if m.path == "vat.by_service" {
			foundBySvc = true
			break
		}
	}
	if !foundBySvc {
		t.Fatalf("expected vat.by_service miss when 'sorted without VAT' is absent from header:\n%s", stripped)
	}
}

// Regression test: renderAddonVersions with two builds of the same version
// verifies per-row "*" star binding regardless of display_name (including the
// word "Latest") and handles an empty addon_version cell on one of the builds.
func TestRead_HumanShowsEveryValue_AddonVersionsSameVersionTwoBuilds(t *testing.T) {
	lang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(lang)

	makeJSON := func(displayName, ver, firstAddonVer, secondAddonVer string, firstLatest, secondLatest bool) (string, map[string]any) {
		t.Helper()
		raw := fmt.Sprintf(
			`{"addon":"cert-manager","display_name":%q,"billable":false,"latest":%q,"releases":[`+
				`{"version":%q,"addon_version":%q,"mode":"ACTIVE","kube_versions":">=1.28","ready_workers":1,"namespace":"cert-manager","has_schema":true,"schema_bytes":62,"latest":%t},`+
				`{"version":%q,"addon_version":%q,"mode":"ACTIVE","kube_versions":">=1.28","ready_workers":1,"namespace":"cert-manager","has_schema":false,"schema_bytes":0,"latest":%t}`+
				`]}`,
			displayName, ver,
			ver, firstAddonVer, firstLatest,
			ver, secondAddonVer, secondLatest,
		)
		var ans map[string]any
		if err := json.Unmarshal([]byte(raw), &ans); err != nil {
			t.Fatal(err)
		}
		return raw, ans
	}
	render := func(raw string) string {
		t.Helper()
		var buf strings.Builder
		p := output.NewWithWriter(&buf, output.ModePlain, false)
		if err := renderAddonVersions(p, &buf, raw); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	assertOnlyReleasesLatestMisses := func(t *testing.T, misses []humanMiss, human string) {
		t.Helper()
		got := map[string]bool{}
		for _, m := range misses {
			if m.path != "releases.latest" {
				t.Fatalf("unexpected non-releases.latest miss: %v\n%s", m, human)
			}
			got[m.value] = true
		}
		if !got["true"] || !got["false"] {
			t.Fatalf("expected releases.latest=true and releases.latest=false misses, got %v\n%s", misses, human)
		}
	}

	t.Run("two builds same version 2 and 1", func(t *testing.T) {
		raw, ans := makeJSON("Cert Manager", "v1.9.0", "2", "1", true, false)
		human := render(raw)
		if !shownInHumanForm("k8s_addon_versions releases.latest", "true", human, human, ans) {
			t.Fatalf("releases.latest=true failed on valid two-build output:\n%s", human)
		}
		if !shownInHumanForm("k8s_addon_versions releases.latest", "false", human, human, ans) {
			t.Fatalf("releases.latest=false failed on valid two-build output:\n%s", human)
		}
		if misses, _ := readUnrendered("k8s_addon_versions", ans, human, human); len(misses) != 0 {
			t.Fatalf("unexpected misses on two-build addon versions: %v\n%s", misses, human)
		}
	})

	t.Run("A Cert Manager star on right build 1.1.0 passes", func(t *testing.T) {
		raw, ans := makeJSON("Cert Manager", "v1.14.0", "1.1.0", "1.0.0", true, false)
		human := render(raw)
		if misses, _ := readUnrendered("k8s_addon_versions", ans, human, human); len(misses) != 0 {
			t.Fatalf("unexpected misses on valid two-build output: %v\n%s", misses, human)
		}
	})

	t.Run("B Cert Manager star on wrong build 1.0.0 fails on releases.latest", func(t *testing.T) {
		_, ans := makeJSON("Cert Manager", "v1.14.0", "1.1.0", "1.0.0", true, false)
		wrongRaw, _ := makeJSON("Cert Manager", "v1.14.0", "1.1.0", "1.0.0", false, true)
		human := render(wrongRaw)
		misses, _ := readUnrendered("k8s_addon_versions", ans, human, human)
		assertOnlyReleasesLatestMisses(t, misses, human)
	})

	t.Run("C Latest Cert Manager star on wrong build 1.0.0 fails on releases.latest", func(t *testing.T) {
		raw, ans := makeJSON("Latest Cert Manager", "v1.14.0", "1.1.0", "1.0.0", true, false)
		validHuman := render(raw)
		if !strings.Contains(validHuman, "Latest Cert Manager") {
			t.Fatalf("expected display_name with Latest in human output:\n%s", validHuman)
		}
		if misses, _ := readUnrendered("k8s_addon_versions", ans, validHuman, validHuman); len(misses) != 0 {
			t.Fatalf("unexpected misses on valid Latest Cert Manager output: %v", misses)
		}
		wrongRaw, _ := makeJSON("Latest Cert Manager", "v1.14.0", "1.1.0", "1.0.0", false, true)
		human := render(wrongRaw)
		misses, _ := readUnrendered("k8s_addon_versions", ans, human, human)
		assertOnlyReleasesLatestMisses(t, misses, human)
	})

	t.Run("D two builds with empty addon_version on non-latest passes and wrong star fails", func(t *testing.T) {
		raw, ans := makeJSON("Cert Manager", "v1.9.0", "2", "", true, false)
		human := render(raw)
		if !shownInHumanForm("k8s_addon_versions releases.latest", "true", human, human, ans) {
			t.Fatalf("releases.latest=true failed on valid empty addon_version output:\n%s", human)
		}
		if !shownInHumanForm("k8s_addon_versions releases.latest", "false", human, human, ans) {
			t.Fatalf("releases.latest=false failed on valid empty addon_version output:\n%s", human)
		}
		if misses, _ := readUnrendered("k8s_addon_versions", ans, human, human); len(misses) != 0 {
			t.Fatalf("unexpected misses on valid empty addon_version output: %v\n%s", misses, human)
		}
		wrongRaw, _ := makeJSON("Cert Manager", "v1.9.0", "2", "", false, true)
		wrongHuman := render(wrongRaw)
		misses, _ := readUnrendered("k8s_addon_versions", ans, wrongHuman, wrongHuman)
		assertOnlyReleasesLatestMisses(t, misses, wrongHuman)
	})
}

// Regression test: renderAddonVersions binds releases.has_schema to the
// SETTINGS SCHEMA column of each specific (version, addon_version) row, so
// stray " B" / " KB" / "—" text in display_name or other columns/rows cannot
// mask a missing or swapped schema size.
func TestRead_HumanShowsEveryValue_AddonVersionsHasSchemaPerRow(t *testing.T) {
	lang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(lang)

	makeJSON := func(displayName, ver, firstAddonVer, secondAddonVer string, firstHasSchema bool, firstBytes int, secondHasSchema bool, secondBytes int) (string, map[string]any) {
		t.Helper()
		raw := fmt.Sprintf(
			`{"addon":"cert-manager","display_name":%q,"billable":false,"latest":%q,"releases":[`+
				`{"version":%q,"addon_version":%q,"mode":"ACTIVE","kube_versions":">=1.28","ready_workers":1,"namespace":"cert-manager","has_schema":%t,"schema_bytes":%d,"latest":true},`+
				`{"version":%q,"addon_version":%q,"mode":"ACTIVE","kube_versions":">=1.28","ready_workers":0,"namespace":"cert-manager","has_schema":%t,"schema_bytes":%d,"latest":false}`+
				`]}`,
			displayName, ver,
			ver, firstAddonVer, firstHasSchema, firstBytes,
			ver, secondAddonVer, secondHasSchema, secondBytes,
		)
		var ans map[string]any
		if err := json.Unmarshal([]byte(raw), &ans); err != nil {
			t.Fatal(err)
		}
		return raw, ans
	}
	render := func(raw string) string {
		t.Helper()
		var buf strings.Builder
		p := output.NewWithWriter(&buf, output.ModePlain, false)
		if err := renderAddonVersions(p, &buf, raw); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	assertOnlyHasSchemaMisses := func(t *testing.T, misses []humanMiss, human string, wantValues ...string) {
		t.Helper()
		got := map[string]bool{}
		for _, m := range misses {
			if m.path != "releases.has_schema" {
				t.Fatalf("unexpected non-releases.has_schema miss: %v\n%s", m, human)
			}
			got[m.value] = true
		}
		for _, w := range wantValues {
			if !got[w] {
				t.Fatalf("expected releases.has_schema=%s miss, got %v\n%s", w, misses, human)
			}
		}
	}

	t.Run("swapped has_schema across two builds with empty addon_version and misleading display_name fails", func(t *testing.T) {
		displayName := "Has Schema Addon 62 B true false"
		raw, ans := makeJSON(displayName, "v1.9.0", "2", "", true, 62, false, 0)
		validHuman := render(raw)
		if misses, _ := readUnrendered("k8s_addon_versions", ans, validHuman, validHuman); len(misses) != 0 {
			t.Fatalf("unexpected misses on valid output: %v\n%s", misses, validHuman)
		}
		swappedRaw, _ := makeJSON(displayName, "v1.9.0", "2", "", false, 0, true, 62)
		swappedHuman := render(swappedRaw)
		misses, _ := readUnrendered("k8s_addon_versions", ans, swappedHuman, swappedHuman)
		assertOnlyHasSchemaMisses(t, misses, swappedHuman, "true", "false")
	})

	t.Run("KB size in SETTINGS SCHEMA passes on right row and fails when only in display_name", func(t *testing.T) {
		displayName := "Addon 2 KB"
		raw, ans := makeJSON(displayName, "v1.14.0", "1.1.0", "1.0.0", true, 2048, false, 0)
		validHuman := render(raw)
		if !shownInHumanForm("k8s_addon_versions releases.has_schema", "true", validHuman, validHuman, ans) {
			t.Fatalf("releases.has_schema=true failed on valid KB table:\n%s", validHuman)
		}
		if !shownInHumanForm("k8s_addon_versions releases.has_schema", "false", validHuman, validHuman, ans) {
			t.Fatalf("releases.has_schema=false failed on valid KB table:\n%s", validHuman)
		}
		noSchemaRaw, _ := makeJSON(displayName, "v1.14.0", "1.1.0", "1.0.0", false, 0, false, 0)
		noSchemaHuman := render(noSchemaRaw)
		if shownInHumanForm("k8s_addon_versions releases.has_schema", "true", noSchemaHuman, noSchemaHuman, ans) {
			t.Fatalf("releases.has_schema=true falsely accepted '2 KB' from display_name:\n%s", noSchemaHuman)
		}
	})
}

// Regression test: billing_consumption and billing_finops bind each service's
// cost and cost_with_nds to its own row and column (accounting for whole-ruble
// rounding), so totals cannot mask a missing cost and swapped rows/columns fail.
func TestRead_HumanShowsEveryValue_BillingByServicePerRow(t *testing.T) {
	lang := i18n.Lang()
	i18n.SetLang(i18n.EN)
	defer i18n.SetLang(lang)

	const twoSvcCons = `{"period":{"start":"2026-10-01","end":"2026-10-21"},"currency":"RUB",` +
		`"total":300,"total_with_nds":360,"records":2,"scope":"project","project_id":"p-1",` +
		`"by_service":[` +
		`{"service":"Compute VM","cost":197,"cost_with_nds":236.4},` +
		`{"service":"Storage Disk","cost":103,"cost_with_nds":123.6}` +
		`],` +
		`"vat":{"total":"excluding VAT: sum of amount","total_with_nds":"including VAT: sum of amount_nds",` +
		`"by_service":"excluding VAT: amount","by_service.cost_with_nds":"including VAT: amount_nds"}}`

	var ans map[string]any
	if err := json.Unmarshal([]byte(twoSvcCons), &ans); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	p := output.NewWithWriter(&buf, output.ModePlain, false)
	if err := renderBillingConsumption(p, &buf, twoSvcCons); err != nil {
		t.Fatal(err)
	}
	validHuman := buf.String()
	if misses, _ := readUnrendered("billing_consumption", ans, validHuman, validHuman); len(misses) != 0 {
		t.Fatalf("unexpected misses on two-service billing consumption: %v\n%s", misses, validHuman)
	}

	// Swapped sums between the two services must fail on both cost columns.
	swappedRows := strings.ReplaceAll(validHuman, "236 ₽     197 ₽", "124 ₽     103 ₽")
	swappedRows = strings.Replace(swappedRows, "Storage Disk  124 ₽     103 ₽", "Storage Disk  236 ₽     197 ₽", 1)
	if misses, _ := readUnrendered("billing_consumption", ans, swappedRows, swappedRows); len(misses) < 2 {
		t.Fatalf("swapped service rows were not caught: misses=%v\n%s", misses, swappedRows)
	}

	// Swapped With VAT and Without VAT columns on the same row must fail.
	swappedCols := strings.ReplaceAll(validHuman, "236 ₽     197 ₽", "197 ₽     236 ₽")
	if misses, _ := readUnrendered("billing_consumption", ans, swappedCols, swappedCols); len(misses) < 2 {
		t.Fatalf("swapped VAT columns were not caught: misses=%v\n%s", misses, swappedCols)
	}

	// Single service whose cost equals total (300): omitting the Without VAT
	// column must fail even though "300 ₽" appears on the Total line.
	const singleSvcCons = `{"period":{"start":"2026-10-01","end":"2026-10-21"},"currency":"RUB",` +
		`"total":300,"total_with_nds":360,"records":1,"scope":"project","project_id":"p-1",` +
		`"by_service":[{"service":"Compute VM","cost":300,"cost_with_nds":360}],` +
		`"vat":{"total":"excluding VAT: sum of amount","total_with_nds":"including VAT: sum of amount_nds",` +
		`"by_service":"excluding VAT: amount","by_service.cost_with_nds":"including VAT: amount_nds"}}`
	var singleAns map[string]any
	if err := json.Unmarshal([]byte(singleSvcCons), &singleAns); err != nil {
		t.Fatal(err)
	}
	missingWithoutCol := strings.Join([]string{
		"Consumption: project p-1 · 01.10–21.10 (21 days)",
		"Total:             360 ₽ with VAT · 300 ₽ without VAT",
		"Consumption rows:  1",
		"",
		"By service, sums with VAT, sorted without VAT:",
		"Service     With VAT",
		"Compute VM  360 ₽",
	}, "\n")
	misses, _ := readUnrendered("billing_consumption", singleAns, missingWithoutCol, missingWithoutCol)
	foundCostMiss := false
	for _, m := range misses {
		if m.path == "by_service.cost" {
			foundCostMiss = true
		}
	}
	if !foundCostMiss {
		t.Fatalf("total 300 masked missing by_service.cost column: misses=%v", misses)
	}
}

func TestShownAsWritten_Forms(t *testing.T) {
	for _, c := range []struct {
		value, human string
		want         bool
	}{
		{"line one\nline two", "kubeconfig  line one line two", true},
		{"1000", "Balance: 1,000 ₽", true},
		{"1000", "Баланс: 1 000 ₽", true},
		{"1000", "Balance: 100 ₽", false},
		{"END_OF_SUPPORT", "v1.13.0  end of support", true},
		{"ACTIVE", "v1.14.0  active", true},
		{"END_OF_SUPPORT", "v1.13.0  supported", false},
		{"2026-10-19", "19.10–17.11 (30 days)", true},
		{"2026-10-19", "20.10–17.11 (30 days)", false},
		{"ru.AZ-1", "zone ru.AZ-2", false},
	} {
		if got := shownAsWritten(c.value, c.human); got != c.want {
			t.Errorf("shownAsWritten(%q, %q) = %v, want %v", c.value, c.human, got, c.want)
		}
	}
}

// A recorded floating IP is a resource distinct from the VM. The human
// row identifies the receipt; the VM address may belong to a different IP.
func TestStatus_FloatingIPOfRecordedDeployment(t *testing.T) {
	w, _ := withJSONWorld(t)
	_, cleanup := recordDeployment(t, w)
	defer cleanup()
	defer i18n.SetLang(i18n.Lang())
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := sf.ActiveDeployment()
	id, ip := rec.FloatingIPID, rec.VMIP
	if id == "" || id == rec.VMID || ip == "" {
		t.Fatal("fixture must have distinct VM and address IDs and a saved address")
	}
	const controlID = "value\"-with\ntwo\tlines"
	const escapedID = `"value\"-with\ntwo\tlines"`
	for _, lang := range []struct{ code, label, vmLabel, note string }{
		{"en", "Recorded floating IP", "VM IP", "address not verified"},
		{"ru", "Плавающий IP по квитанции", "IP ВМ", "адрес не проверен"},
	} {
		t.Run(lang.code, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang.code)
			i18n.SetLang(lang.code)
			for _, tc := range []struct{ name, status, address, id, quotedID string }{
				{"address and ID", "running", ip, id, strconv.Quote(id)},
				{"replacement address during cleanup", "destroying", "203.0.113.11", id, strconv.Quote(id)},
				{"ID only", "creating", "", id, strconv.Quote(id)},
				{"control characters with address", "running", ip, controlID, escapedID},
				{"control characters without address", "destroying", "", controlID, escapedID},
				{"legacy without ID", "running", ip, "", ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rec.Status, rec.VMIP, rec.FloatingIPID = tc.status, tc.address, tc.id
					if err := state.Write(path, sf); err != nil {
						t.Fatal(err)
					}
					code, out, errOut := runCLI(t, "", "status", "--no-refresh")
					if code != 0 {
						t.Fatal(code, errOut)
					}
					var rows []string
					vmRowSeen := false
					for _, line := range strings.Split(out, "\n") {
						line = strings.Join(strings.Fields(line), " ")
						if line == strings.TrimSpace(lang.vmLabel+" "+tc.address) {
							vmRowSeen = true
						}
						if strings.HasPrefix(line, lang.label+" ") {
							rows = append(rows, line)
						}
					}
					want := ""
					if tc.id != "" {
						want = lang.label + " ID " + tc.quotedID + " (" + lang.note + ")"
					}
					if !vmRowSeen || strings.Join(rows, "\n") != want {
						t.Fatalf("VM address row present: %v, receipt row: %q, want %q", vmRowSeen, rows, want)
					}
					code, out, errOut = runCLI(t, "", "status", "--no-refresh", "--json")
					var answer map[string]any
					if err := json.Unmarshal([]byte(out), &answer); code != 0 || err != nil {
						t.Fatal(code, err, errOut)
					}
					fip, present := answer["floating_ip_id"]
					if answer["vm_id"] != rec.VMID || answer["vm_ip"] != tc.address || present != (tc.id != "") || (present && fip != tc.id) {
						t.Fatalf("status JSON does not match the receipt: %+v", answer)
					}
				})
			}
		})
	}
}
