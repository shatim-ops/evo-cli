// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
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
		for _, miss := range valueMisses(answer, human, readForm) {
			key := c.tool.Name + " " + miss.path
			if shownAsWritten(miss.value, human) {
				continue
			}
			if shownInHumanForm(key, miss.value, human, out, answer) {
				continue
			}
			if namedBySibling(answer, miss.path, miss.value, human) {
				verified[key] = true
				continue
			}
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
	case "billing_finops runway_note":
		// The Runway card row states the same note after its label.
		note := strings.TrimPrefix(value, "runway ")
		return strings.Contains(oneLine, "Runway: "+note)
	case "doctor checks.http_status":
		// Reachability probes omit the raw status code without --verbose
		// because the API root answers 404 while proving reachability.
		code, err := strconv.Atoi(value)
		return err == nil && code >= 100 && code < 500 && strings.Contains(human, "reachable")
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
	case "k8s_addon_versions releases.has_schema":
		if !strings.Contains(human, "SETTINGS SCHEMA") {
			return false
		}
		if value == "true" {
			return strings.Contains(human, " B") || strings.Contains(human, " KB")
		}
		return strings.Contains(human, "—")
	case "k8s_addon_versions releases.latest":
		m, _ := answer.(map[string]any)
		latest, _ := m["latest"].(string)
		if latest != "" {
			return strings.Contains(human, latest+" *")
		}
		return strings.Contains(human, "No version to install")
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
	default:
		if strings.HasPrefix(key, "billing_consumption vat.") || strings.HasPrefix(key, "billing_finops vat.") {
			switch {
			case strings.HasPrefix(value, "including VAT:"):
				return strings.Contains(human, "with VAT")
			case strings.HasPrefix(value, "excluding VAT:"):
				return strings.Contains(human, "without VAT")
			}
		}
	}
	return false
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
	for _, c := range []struct {
		name, key, value, human, out string
		answer                       any
		want                         bool
	}{
		{"currency rub", "billing_consumption currency", "RUB", "Total: 1,000 ₽", "", nil, true},
		{"currency rub missing sign", "billing_consumption currency", "RUB", "Total: 1,000", "", nil, false},
		{"currency non-rub", "billing_finops currency", "USD", "Total: 1,000 ₽", "", nil, false},
		{"vat incl", "billing_finops vat.total_cost_with_nds", "including VAT: sum of amount_nds", "10 ₽ with VAT", "", nil, true},
		{"vat excl", "billing_consumption vat.total", "excluding VAT: sum of amount", "10 ₽ without VAT", "", nil, true},
		{"vat mismatch", "billing_consumption vat.total", "excluding VAT: sum of amount", "10 ₽ with VAT", "", nil, false},
		{"runway note", "billing_finops runway_note", "runway not computed: the balance is the agreement's", "Runway:   not computed: the balance is the agreement's", "", nil, true},
		{"doctor http_status", "doctor checks.http_status", "200", "ok  IAM  iam.api.cloud.ru reachable (5ms)", "", nil, true},
		{"doctor http_status unreachable", "doctor checks.http_status", "200", "fail  IAM  timeout", "", nil, false},
		{"tool to cli", "image_get create.tool", "provision", "  evo vm create <vm-name> --image Ubuntu", "", nil, true},
		{"tool to cli wrong cmd", "k8s_addons addons.deploy_with.tool", "k8s_add_addon", "evo vm create", "", nil, false},
		{"image role", "image_get fields.role", images.RoleKey, "evo: the SSH key", "", nil, true},
		{"image role mismatch", "image_get fields.role", images.RoleKey, "evo: the login", "", nil, false},
		{"has_schema true", "k8s_addon_versions releases.has_schema", "true", "SETTINGS SCHEMA\n62 B", "", nil, true},
		{"has_schema false", "k8s_addon_versions releases.has_schema", "false", "SETTINGS SCHEMA\n—", "", nil, true},
		{"releases latest", "k8s_addon_versions releases.latest", "true", "v1.14.0 *", "", map[string]any{"latest": "v1.14.0"}, true},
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
