// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// The --json of a command is the JSON of its tool (spec.md REQ-8, C4): for
// every tool with a command, the arguments of parityArgs, on the fake cloud
// of the parity tests, 'evo <command> --json --yes' prints to stdout what
// the tool's handler answers to the same arguments with confirmed=true,
// byte for byte; logs, whose answer is the log as text (owner's decision
// Q7), prints that text. The commands that give something else are the
// closed list jsonAliasCompat, each with the reason and the form it gives
// instead.

// jsonCompat is a command whose --json is not its tool's answer as is: why
// (reason), and what it is instead (check: "" when cmdOut is that form of
// the tool's answer text).
type jsonCompat struct {
	reason string
	// check is the form of the answer (TestParity_JSONEqualsTool); nil:
	// the answer is the tool's.
	check func(cmdOut, cmdErr, text string) string
	// onError is what the command gives where its tool fails with the
	// error text (TestParity_ErrorReasonEqualsTool): applies is false for
	// an error the command gives as the tool does; why is "" when the
	// command gives that. nil: every error is the tool's.
	onError func(code int, cmdOut, cmdErr, text string) (why string, applies bool)
}

// jsonAliasCompat are the commands whose --json is not the answer of their
// tool byte for byte, and why: the forms v1.0 gave, kept until v2.0
// (spec.md §4), and the differences that cannot be closed without taking
// a key or a value away from one of the two surfaces (in 1.2 only Q1
// breaks). An entry whose command does give the tool's answer fails
// TestParity_JSONEqualsTool: it is dropped, not kept "just in case".
// agentSkillCompat: the card of a terminal and the card of the server.
var agentSkillCompat = jsonCompat{
	reason: "карточка группы: команда печатает её для терминала (колонка Command, отсылки к evo …), инструмент по MCP — без них: ответ сервера не называет путь в обход его ограничений (заключение «Риска» 160); строки инструментов те же",
	check: func(cmdOut, _, text string) string {
		cmd, tool := parseObject(cmdOut), parseObject(text)
		if cmd["group"] == nil {
			// No group: the command prints the rules of the skill for an
			// agent with a terminal, a local text; the tool lists the
			// groups.
			if s, _ := cmd["skill"].(string); s == "" || tool["groups"] == nil {
				return "without a group: the command gives no rules, or the tool no groups"
			}
			return ""
		}
		ofCmd, ofTool := fmt.Sprint(cmd["skill"]), fmt.Sprint(tool["skill"])
		if cmd["group"] != tool["group"] || !strings.Contains(ofCmd, "| Command |") {
			return "the card of the command is not the card of a terminal for the same group"
		}
		row := regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)`")
		a, b := row.FindAllStringSubmatch(ofCmd, -1), row.FindAllStringSubmatch(ofTool, -1)
		if len(a) == 0 || len(a) != len(b) {
			return "the two cards name other tools"
		}
		for i := range a {
			if a[i][1] != b[i][1] {
				return "the two cards name other tools"
			}
		}
		if strings.Contains(ofTool, "`evo ") {
			return "the card of the tool names a command of the terminal"
		}
		return ""
	},
}

var jsonAliasCompat = map[string]jsonCompat{
	"evo agent skill": agentSkillCompat,
	"evo list-zones": {
		reason: "скрытый устаревший алиас evo vm zones: --json — массив zones из ответа инструмента, как с v1.0; до v2.0 (spec.md §4)",
		check: func(cmdOut, cmdErr, text string) string {
			return arrayOfAnswer(cmdOut, cmdErr, text, "zones", "evo list-zones is deprecated")
		}},
	"evo list-images": {
		reason: "скрытая устаревшая команда list_images (evo image list): --json — массив images из ответа инструмента, пустой — без вывода, как с v1.0; до v2.0",
		check: func(cmdOut, cmdErr, text string) string {
			return arrayOfAnswer(cmdOut, cmdErr, text, "images", "evo list-images is deprecated")
		}},
	"evo project list": {
		reason: "алиас evo org projects: ответ Organization API с ошибкой (и 5xx) — пометка note и активный проект, код 0, как с v1.0 (QA r3 C3); инструмент так делает только для 400, 403 и 404; до v2.0 (engineCommands)",
		onError: func(code int, cmdOut, _, text string) (string, bool) {
			cmd := parseObject(cmdOut)
			msg, _ := parseObject(text)["error"].(string)
			switch {
			case !strings.HasPrefix(msg, "Organization API: HTTP "):
				return "", false // no answer of the Organization API: the tool's error
			case code != 0:
				return fmt.Sprintf("exit %d, not 0", code), true
			case cmd["projects"] != nil || cmd["active"] != pvProject || cmd["note"] != tools.ScopeText(0, false):
				return "not the note with the active project", true
			}
			return "", true
		}},
	// The two below are questions to the owner (report of PR 6): each
	// surface has a key the other lacks and both have status with other
	// values, so neither can take the other's form without losing a key
	// or a value one of them gives since v1.0 (CLI) or v1.1 (MCP).
	"evo deploy": {
		reason: "итог движка, как с v1.0: status deployed/unchanged, vm_id, vm_ip, vm_name, zone_name, flavor, ports, verify…; инструмент — status ok, deployment (запись state) и log. " +
			"Ключ status есть у обоих с разными значениями — свести без потери нельзя (в 1.2 ломается только Q1): вопрос владельцу",
		check: func(cmdOut, _, text string) string {
			cmd, tool := parseObject(cmdOut), parseObject(text)
			dep, _ := tool["deployment"].(map[string]any)
			switch {
			case tool["status"] != "ok" || dep == nil:
				return "the tool's answer is not status ok with the deployment"
			case cmd["status"] != "deployed" && cmd["status"] != "unchanged":
				return fmt.Sprintf("status %v, not deployed or unchanged", cmd["status"])
			case cmd["vm_id"] != dep["vm_id"] || cmd["vm_ip"] != dep["vm_ip"]:
				return "vm_id or vm_ip is not the deployment's"
			}
			return ""
		}},
	"evo destroy": {
		reason: "итог движка, как с v1.0: status destroyed с vm_id, vm_ip, vm_name; инструмент без терминала называет цель (P2) — " +
			"ответ удаления по vm_id: status ok и deleted_vm. Ключ status есть у обоих с разными значениями — свести без потери нельзя: " +
			"вопрос владельцу. Без развёртывания ответы одни (status none, W5)",
		check: func(cmdOut, _, text string) string {
			cmd, tool := parseObject(cmdOut), parseObject(text)
			switch {
			case tool["status"] != "ok":
				return "the tool's answer is not status ok"
			case cmd["status"] == "destroyed" && tool["deleted_vm"] == cmd["vm_id"]:
			default:
				return fmt.Sprintf("status %v is not the VM the tool deleted", cmd["status"])
			}
			return ""
		}},
	"evo doctor": {
		reason: "проверки машины, где запущена команда, — версия evo, файлы настроек и их права, kubectl и helm в PATH — часть ответа только в CLI " +
			"(tools.Caller.Doctor): по MCP это были бы пути и программы сервера (REQ-11). Не прошли только проверки связи — код 1 и reason ERROR, " +
			"как с v1.0, у инструмента API_UNREACHABLE (тот же код 1): вопрос владельцу",
		check: func(cmdOut, _, text string) string {
			var tool struct {
				Checks         []tools.DoctorCheck `json:"checks"`
				OK             bool                `json:"ok"`
				AccessFileNote string              `json:"access_file_note,omitempty"`
			}
			if err := json.Unmarshal([]byte(text), &tool); err != nil {
				return "the tool's answer is not doctor's"
			}
			// The CLI's part is the same on this machine; the probes take
			// their own time in each run.
			wantObj := map[string]any{"checks": doctorLocal(tool.Checks), "ok": tool.OK}
			if tool.AccessFileNote != "" {
				wantObj["access_file_note"] = tool.AccessFileNote
			}
			want := sameVolatile(toJSONText(wantObj))
			if got := sameVolatile(cmdOut); !reflect.DeepEqual(parseObject(got), parseObject(want)) {
				return "not the tool's checks with the CLI's around them: " + jsonDiff(got, want)
			}
			return ""
		},
		onError: func(code int, _, cmdErr, text string) (string, bool) {
			if parseObject(text)["reason"] != clerrors.CodeAPIUnreachable {
				return "", false // the configuration or the key: the tool's error
			}
			if env, _ := errorEnvelope(cmdErr); code != clerrors.ExitGeneral || env.Reason != clerrors.ReasonGeneral {
				return fmt.Sprintf("exit %d, reason %s, not 1 and ERROR", code, env.Reason), true
			}
			return "", true
		}},
}

// textAnswer are the tools whose answer is text, not JSON, with the
// reason: their command prints that text as it is.
var textAnswer = map[string]string{
	"logs": "ответ — текст журнала (решение владельца Q7, единственное исключение C4)",
}

// jsonCase is one command of a tool with the arguments it gives the tool.
type jsonCase struct {
	path  string // "evo vm get", "evo destroy"
	state string // the state of the directory, when the command has several
	tool  tools.Tool
	line  []string       // the command line without --json --yes; nil: built from args when the case runs
	args  map[string]any // the tool's arguments for the same input
	stdin string         // what the command reads on stdin (a secret given by --<flag>-file -)
	setup func(t *testing.T, w parityWorld) (map[string]any, func())
}

// jsonCases are the commands of every tool with a command: the command its
// CLISpec names (a tree, or an engine command of engineCommands), deploy in
// its other states, and the aliases engineCommands lists, each with the
// arguments of parityArgs. A tool with a command and no entry in
// parityArgs, or an entry that is no tool, is reported in bad.
func jsonCases(t *testing.T) (cases []jsonCase, withCommand int, bad []string) {
	t.Helper()
	reg := newRegistry()
	commands := commandsByTool()
	for name := range parityArgs {
		if _, ok := reg.Lookup(name); !ok {
			bad = append(bad, name+": in parityArgs, but no tool")
		}
	}
	for _, tl := range reg.Tools() {
		if tl.CLI.Verb == "" {
			continue
		}
		withCommand++
		args, ok := parityArgs[tl.Name]
		if !ok {
			bad = append(bad, tl.Name+": has a command and no entry in parityArgs")
			continue
		}
		jc := jsonCase{tool: tl, args: args, setup: paritySetup[tl.Name]}
		if ec, engine := engineCommandOf(tl.Name); engine {
			jc.path, jc.line = ec.Path, engineLine(t, ec, args)
		} else if c, ok := commands[tl.Name]; ok {
			jc.path = strings.Join(strings.Fields("evo "+c.group.Name+" "+c.cmd.Verb), " ")
		} else {
			bad = append(bad, tl.Name+": no command in the trees")
			continue
		}
		cases = append(cases, jc)
	}
	// deploy in its other states: the directory has a deployment, which it
	// updates, or which runs the compose file as it is.
	if dep, ok := reg.Lookup("deploy"); ok {
		cases = append(cases,
			jsonCase{path: "evo deploy", state: "deployment recorded", tool: dep, line: []string{"deploy"}, args: parityArgs["deploy"], setup: recordDeployment},
			jsonCase{path: "evo deploy", state: "compose unchanged", tool: dep, line: []string{"deploy"}, args: parityArgs["deploy"], setup: recordUnchanged})
	}
	// The aliases, with what each gives its tool.
	for _, ec := range engineCommands {
		if ec.Alias == "" {
			continue
		}
		tl, _ := reg.Lookup(ec.Tool)
		jc := jsonCase{path: ec.Path, tool: tl, line: strings.Fields(strings.TrimPrefix(ec.Path, "evo ")), args: map[string]any{}}
		if ec.Tool == "destroy" {
			// destroy without vm_id: the deployment of the directory, and
			// a directory without one.
			// With a deployment, the tool names it: a confirmed call
			// without a terminal names its target (P2), the command
			// deletes the deployment of its directory.
			nothing := jc
			nothing.state = "no deployment"
			jc.state, jc.setup = "deployment recorded", recordDeployment
			jc.args = map[string]any{"vm_id": parityVM}
			cases = append(cases, nothing)
		}
		cases = append(cases, jc)
	}
	return cases, withCommand, bad
}

// engineLine is the command line of the engine command ec for the tool
// arguments args: each argument as the flag of ec that gives it.
func engineLine(t *testing.T, ec engineCommand, args map[string]any) []string {
	t.Helper()
	line := strings.Fields(strings.TrimPrefix(ec.Path, "evo "))
	flagOf := map[string]string{}
	for flag, arg := range ec.Flags {
		flagOf[arg] = flag
	}
	for _, k := range sortedKeys(args) {
		flag, ok := flagOf[k]
		switch {
		case !ok:
			t.Fatalf("%s: argument %s has no flag", ec.Path, k)
		case flag == "no-refresh": // refresh=false
			if args[k] == false {
				line = append(line, "--no-refresh")
			}
		default:
			line = append(line, "--"+flag+"="+flagText(args[k]))
		}
	}
	return line
}

// jsonRun is what the command of a case printed and what its tool
// answered, each run in the world as the case's setup leaves it.
type jsonRun struct {
	code        int
	out, errOut string
	text        string
	isErr       bool
	// cliWrites, toolWrites: what each sent the cloud that is not a read
	// (a preview reads only), with the bodies.
	cliWrites, toolWrites []string
}

// runJSONCase runs the command of c with --json --yes, then calls its
// tool with the same arguments and confirmed=true, the fake cloud put back
// before each.
func runJSONCase(t *testing.T, c jsonCase, w parityWorld, fake *jsonFake) jsonRun {
	t.Helper()
	prepare := func() (map[string]any, func()) {
		args := copyArgs(c.args)
		if c.setup == nil {
			return args, func() {}
		}
		extra, done := c.setup(t, w)
		for k, v := range extra {
			args[k] = v
		}
		return args, done
	}
	markers := provisionMarkers{}
	reset, takeWrites := fake.reset, func() []string {
		ws := fake.takeWrites()
		for i := range ws {
			ws[i] = sameVolatile(markers.comparableWrite(t, c.tool.Name, ws[i]))
		}
		sort.Strings(ws)
		return ws
	}
	var r jsonRun
	args, done := prepare()
	line := c.line
	if line == nil {
		cmd := commandsByTool()[c.tool.Name]
		line = parityCommandOf(t, cmd.group, cmd.cmd, c.tool, args).tree
	}
	reset()
	newProcess()
	// The command runs in Russian, the CLI's default, and the tool in the
	// language of the test (English, as evo mcp): --json is the machine's
	// answer, English whatever the language of the person (D6, owner's
	// decision 14.11).
	lang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	r.code, r.out, r.errOut = runCLI(t, c.stdin, append([]string{"--json", "--yes"}, line...)...)
	i18n.SetLang(lang)
	r.cliWrites = takeWrites()
	done()
	forgetRun(w)

	args, done = prepare()
	args["confirmed"] = true
	reset()
	newProcess()
	flagJSON, flagDryRun, flagYes = false, false, false
	tl, _ := newRegistry().Lookup(c.tool.Name)
	r.text, r.isErr = callWithApproval(tl, context.Background(), args)
	if (c.tool.Name == "k8s_upgrade" || c.tool.Name == "k8s_nodepool_upgrade" || c.tool.Decl.Embedded && c.tool.Mutating) && parseObject(r.text)["status"] == "confirmation_required" {
		if len(takeWrites()) != 0 {
			t.Fatalf("%s: first confirmed=true without preview wrote to the cloud", c.tool.Name)
		}
		if pid, _ := parseObject(r.text)["preview_id"].(string); pid != "" {
			args["preview_id"] = pid
		}
		r.text, r.isErr = callWithApproval(tl, context.Background(), args)
	}
	r.toolWrites = takeWrites()
	done()
	// What the command or the tool recorded (deploy writes the state) is
	// not the next case's.
	forgetRun(w)
	r.out, r.text = sameVolatile(r.out), sameVolatile(r.text)
	return r
}

// planID is the id deploy_plan gives each plan: two calls make two plans;
// stamp is a time of the call (expires_at of a plan); planName is the minute
// deployplan.Resolve names a VM by when the plan names none; latency is how
// long a probe of doctor took; failedReads is how many reads a wait at its
// limit made; deployKey is the fingerprint of the agent's deploy key, which
// each world makes anew. Floating IP names are deterministic and compared
// literally. The TTL of the token is not masked: the world's clock is stopped
// (stoppedClock).
var (
	planID           = regexp.MustCompile(`plan-[0-9a-f]{12,}`)
	previewIDJSON    = regexp.MustCompile(`("preview_id":\s*")([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(")`)
	previewIDText    = regexp.MustCompile(`(preview_id:\s+)([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)
	previewTokenJSON = regexp.MustCompile(`("preview_token":\s*")pt-[0-9a-f]{24}(")`)
	previewTokenText = regexp.MustCompile(`((?:preview[_ ]token|токен превью):\s+)pt-[0-9a-f]{24}\b`)
	stamp            = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)
	planName         = regexp.MustCompile(`-\d{8}-\d{4}\b`)
	latency          = regexp.MustCompile(`reachable \(\d+(\.\d)?m?s\)`)
	// failedReads: the reads of a wait that ended at its limit — how many
	// fit in it depends on the clock of the call (waitReads).
	failedReads = regexp.MustCompile(`"failed_reads": \d+`)
	// deployKey: the preview of deploy_apply (FB180-7); its comment is
	// quoted, and the quotes escaped once more inside a JSON string.
	deployKey = regexp.MustCompile(`SHA256:[A-Za-z0-9+/]+(( \\?"[^"\\]*\\?")? \((the agent's deploy key of evo|ключ развёртывания evo для агента)\))`)
	// deployPreviewTokenRe: the one-use random token issued on each deploy preview.
	deployPreviewTokenRe = regexp.MustCompile(`"preview_token":\s*"[0-9a-f]{32}"`)
)

// sameVolatile reads the ids and the times each call makes anew as one.
func sameVolatile(s string) string {
	s = planID.ReplaceAllString(sameJobID(s), "plan-<id>")
	s = previewIDJSON.ReplaceAllString(s, `${1}<preview-id>${3}`)
	s = previewIDText.ReplaceAllString(s, `${1}<preview-id>`)
	s = previewTokenJSON.ReplaceAllString(s, `${1}<preview-token>${2}`)
	s = previewTokenText.ReplaceAllString(s, `${1}<preview-token>`)
	s = stamp.ReplaceAllString(s, "<time>")
	s = planName.ReplaceAllString(s, "-<minute>")
	s = deployKey.ReplaceAllString(s, "SHA256:<deploy key>$1")
	s = deployPreviewTokenRe.ReplaceAllString(s, `"preview_token": "<token>"`)
	s = failedReads.ReplaceAllString(s, `"failed_reads": "<n>"`)
	return latency.ReplaceAllString(s, "reachable (<latency>)")
}

func TestParity_SameVolatileKeepsDeterministicFIPNamesLiteral(t *testing.T) {
	base := sameVolatile(`{"floating_ip_name":"fip-web-boot"}`)
	fallback := sameVolatile(`{"floating_ip_name":"fip-web-boot1"}`)
	if base != `{"floating_ip_name":"fip-web-boot"}` || fallback != `{"floating_ip_name":"fip-web-boot1"}` {
		t.Fatalf("deterministic FIP names were normalized: base=%s fallback=%s", base, fallback)
	}
	if base == fallback {
		t.Fatalf("base and occupied-name fallback compared equal after normalization: %s", base)
	}
	if got := sameVolatile(`{"preview_token":"pt-0123456789abcdef01234567"}`); got != `{"preview_token":"<preview-token>"}` {
		t.Fatalf("preview_token JSON normalization = %s", got)
	}
	if got := sameVolatile("  preview token: pt-0123456789abcdef01234567\n"); got != "  preview token: <preview-token>\n" {
		t.Fatalf("preview token EN text normalization = %s", got)
	}
	if got := sameVolatile("  токен превью: pt-0123456789abcdef01234567\n"); got != "  токен превью: <preview-token>\n" {
		t.Fatalf("preview token RU text normalization = %s", got)
	}
	if got := sameVolatile("  plan: plan-0123456789ab\n"); strings.Contains(got, "<preview-token>") {
		t.Fatalf("human preview without preview token must not match <preview-token>: %s", got)
	}
}

func pinStateDir(t *testing.T) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	old := stateDir
	stateDir = func() (string, error) { return cwd, nil }
	t.Cleanup(func() { stateDir = old })
}

func TestParity_JSONEqualsTool(t *testing.T) {
	w, fake := withJSONWorld(t)
	pinStateDir(t)
	cases, withCommand, bad := jsonCases(t)
	compat := 0
	seen, logged, needed := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range cases {
		r := runJSONCase(t, c, w, fake)
		seen[c.path] = true
		name := c.path
		if c.state != "" {
			name += " (" + c.state + ")"
		}
		what := fmt.Sprintf("%s (%s): exit %d out=%s err=%s; tool: %s", name, c.tool.Name, r.code, clipLine(r.out), clipLine(r.errOut), clipLine(r.text))
		switch {
		case r.isErr:
			bad = append(bad, "the tool fails on the fake cloud (give the fake what it needs): "+what)
			continue
		case r.code != 0:
			bad = append(bad, "the command fails where the tool does not: "+what)
			continue
		}
		if !reflect.DeepEqual(r.cliWrites, r.toolWrites) {
			// The same input makes the same change: what the command and
			// the tool send the cloud, beyond the reads of a preview.
			bad = append(bad, fmt.Sprintf("%s: the command and the tool write other things to the cloud:\n  command: %s\n  tool:    %s",
				name, clipLine(strings.Join(r.cliWrites, " | ")), clipLine(strings.Join(r.toolWrites, " | "))))
		}
		equal := r.out == r.text+"\n"
		if textAnswer[c.tool.Name] != "" {
			equal = r.out == r.text
		}
		if ca, ok := jsonAliasCompat[c.path]; ok && ca.check != nil {
			switch why := ca.check(r.out, r.errOut, r.text); {
			case equal:
				// This state needs no alias; another may (evo destroy:
				// with no deployment the answers are one, with one not).
			case why != "":
				bad = append(bad, c.path+": not the form jsonAliasCompat gives ("+why+"): "+what)
			default:
				needed[c.path] = true
				compat++
				if !logged[c.path] {
					t.Logf("%s: %s", c.path, ca.reason)
					logged[c.path] = true
				}
			}
			continue
		}
		if !equal {
			bad = append(bad, "--json is not the tool's answer: "+what+"\n  "+jsonDiff(r.out, r.text))
		}
	}
	for path, ca := range jsonAliasCompat {
		if !seen[path] {
			bad = append(bad, path+": in jsonAliasCompat, but no command of a tool")
		}
		if seen[path] && ca.check != nil && !needed[path] {
			bad = append(bad, path+": in jsonAliasCompat, but --json is the tool's answer in every state: drop the entry")
		}
		if ca.reason == "" || ca.check == nil && ca.onError == nil {
			bad = append(bad, path+": an entry of jsonAliasCompat needs a reason and a check")
		}
	}
	t.Logf("tools with a command: %d; commands compared: %d, of them in jsonAliasCompat: %d", withCommand, len(cases), compat)
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// jsonDiff names the keys whose values differ between two JSON objects.
func jsonDiff(a, b string) string {
	var am, bm map[string]any
	if json.Unmarshal([]byte(a), &am) != nil || json.Unmarshal([]byte(b), &bm) != nil {
		return "not two JSON objects"
	}
	var keys []string
	for k := range am {
		if _, ok := bm[k]; !ok {
			keys = append(keys, k+" (command only)")
		} else if !reflect.DeepEqual(am[k], bm[k]) {
			keys = append(keys, k)
		}
	}
	for k := range bm {
		if _, ok := am[k]; !ok {
			keys = append(keys, k+" (tool only)")
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return "the same values, other bytes"
	}
	return "keys: " + strings.Join(keys, ", ")
}

func copyArgs(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// The errors of a command are the errors of its tool (spec.md REQ-8): for
// every command of TestParity_JSONEqualsTool, with the same arguments, on
// a cloud whose every API fails the same way — HTTP 404, HTTP 500, 403, no
// answer at all — the command fails exactly when the tool does, the reason
// of its stderr envelope ({"error":{"reason":…}}) is the reason of the
// tool's answer, and its exit code is the code docs/exit-codes.md gives
// that reason (the code of the envelope too). A command that reads no API
// (status without a deployment, deploy list) succeeds on both.
func TestParity_ErrorReasonEqualsTool(t *testing.T) {
	w, fake := withJSONWorld(t)
	pinStateDir(t)
	cases, _, bad := jsonCases(t)
	faults := []struct {
		name string
		fail func(*http.Request) (*http.Response, error)
	}{
		{"HTTP 404", httpFault(404, `{"message":"not found","code":"not_found"}`)},
		// Object Storage answers 400 here and below: minio repeats a 5xx
		// and a failed connection for ~8 s.
		{"HTTP 500", func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "s3.cloud.ru" {
				return s3BadRequest(r)
			}
			return httpFault(500, `{"message":"internal error"}`)(r)
		}},
		{"HTTP 403", httpFault(403, `{"message":"forbidden","code":"permission_denied"}`)},
		// No answer: a certificate the system does not trust (a proxy that
		// inspects TLS), which no client repeats — a refused connection
		// is, with waits of seconds.
		{"no answer", func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "s3.cloud.ru" {
				return s3BadRequest(r)
			}
			return nil, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
		}},
	}
	reasons := map[string]int{}
	compat := map[string]bool{}
	failed, succeeded := 0, 0
	for _, f := range faults {
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				return fake.answer(r), nil // the kube token: the call fails at the cluster
			}
			return f.fail(r)
		}
		for _, c := range cases {
			name := c.path
			if c.state != "" {
				name += " (" + c.state + ")"
			}
			r := runJSONCase(t, c, w, fake)
			env, failedCLI := errorEnvelope(r.errOut)
			reason, _ := parseObject(r.text)["reason"].(string)
			what := fmt.Sprintf("%s, %s: exit %d err=%s; tool: %s", name, f.name, r.code, clipLine(r.errOut), clipLine(r.text))
			if ca, ok := jsonAliasCompat[c.path]; ok && ca.onError != nil && r.isErr {
				if why, applies := ca.onError(r.code, r.out, r.errOut, r.text); applies {
					if why != "" {
						bad = append(bad, c.path+": not what jsonAliasCompat gives where the tool fails ("+why+"): "+what)
					}
					compat[c.path] = true
					continue
				}
			}
			switch {
			case !r.isErr && r.code == 0:
				succeeded++
				continue
			case !r.isErr:
				bad = append(bad, "the command fails where the tool does not: "+what)
			case r.code == 0 || !failedCLI:
				bad = append(bad, "the tool fails where the command does not: "+what)
			case env.Reason != reason:
				bad = append(bad, fmt.Sprintf("reason %s ≠ the tool's %s: %s", env.Reason, reason, what))
			case r.code != clerrors.ExitCode(clerrors.New(reason, "", "")) || env.Code != r.code:
				bad = append(bad, fmt.Sprintf("exit %d (envelope %d), but %s exits %d (docs/exit-codes.md): %s",
					r.code, env.Code, reason, clerrors.ExitCode(clerrors.New(reason, "", "")), what))
			case cyrillic.MatchString(env.Message+env.Hint) && !cyrillic.MatchString(r.text):
				// The command runs in Russian (runJSONCase): its --json
				// error is English, as the tool's (D6).
				bad = append(bad, fmt.Sprintf("the --json error is not English: %q %q: %s", env.Message, env.Hint, what))
			case parseObject(r.text)["access_denied"] == true && env.Details["access_denied"] != true:
				// A refusal of rights says so on both surfaces (A10).
				bad = append(bad, "access_denied of the tool is not in the envelope's details: "+what)
			default:
				failed++
				reasons[reason]++
			}
		}
	}
	var counts []string
	for _, r := range sortedKeysInt(reasons) {
		counts = append(counts, fmt.Sprintf("%s %d", r, reasons[r]))
	}
	t.Logf("commands: %d, faults: %d; failed alike: %d (%s); succeeded on both: %d", len(cases), len(faults), failed, strings.Join(counts, ", "), succeeded)
	for path, ca := range jsonAliasCompat {
		if ca.onError != nil && !compat[path] {
			bad = append(bad, path+": jsonAliasCompat says what it gives where its tool fails, but the tool never failed")
		} else if compat[path] {
			t.Logf("%s: %s", path, ca.reason)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// httpFault answers every request with status and body.
func httpFault(status int, body string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return w.Result(), nil
	}
}

// s3BadRequest is the 400 of Object Storage.
func s3BadRequest(r *http.Request) (*http.Response, error) {
	return httpFault(400, `<Error><Code>BadRequest</Code><Message>bad request</Message></Error>`)(r)
}

// cliError is the error envelope of a command with --json.
type cliError struct {
	Code      int            `json:"code"`
	Reason    string         `json:"reason"`
	Message   string         `json:"message"`
	Hint      string         `json:"hint"`
	Details   map[string]any `json:"details"`
	Untrusted []string       `json:"_untrusted"`
}

// errorEnvelope is the last {"error":…} line of stderr.
func errorEnvelope(stderr string) (cliError, bool) {
	var out cliError
	found := false
	for _, line := range strings.Split(stderr, "\n") {
		var env struct {
			Error *cliError `json:"error"`
		}
		if json.Unmarshal([]byte(line), &env) == nil && env.Error != nil {
			out, found = *env.Error, true
		}
	}
	return out, found
}

func sortedKeysInt(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// callWithApproval exercises the same two calls as a stateful MCP client.
// A declined or interrupted preview never authorizes a write.
func callWithApproval(t tools.Tool, ctx context.Context, args map[string]any) (string, bool) {
	if t.Decl.BindsPreview() && args["confirmed"] == true {
		ctx = tools.WithConsentSession(ctx, tools.NewEphemeralConsentSession("test"))
		args = maps.Clone(args)
		delete(args, "confirmed")
		text, failed := t.Handler(ctx, args)
		m := parseObject(text)
		if m["preview_id"] == nil || m["interrupted"] != nil {
			return text, failed
		}
		args["confirmed"] = true
		args["preview_id"] = m["preview_id"]
	}
	return t.Handler(ctx, args)
}
