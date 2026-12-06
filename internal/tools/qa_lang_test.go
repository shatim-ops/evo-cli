// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// QA-11 (QA 20.10): при русском языке CLI в половине ошибок message был
// английским при русском hint («provision: pass image or image_id, not
// both» + «Проверьте аргументы»), а в части — и hint («1 — a zonal control
// plane…»). docs/exit-codes.md: сообщения и подсказки — на языке CLI.
//
// Обход: каждый зарегистрированный инструмент вызывается с пустыми, неполными и
// неверными аргументами и с каждым значением enum (облако — транспорт,
// отвечающий 500, 404 и 200 с пустыми списками; ещё раз — без ключей S3,
// образа и проекта). Проверяются поля ошибок, предупреждений, успехов и
// частичных исходов. В режиме ru ищется английская фраза, в en — кириллица. Текст
// ответа API, Go и библиотеки S3 (foreignRE) остаётся как есть.

// A URL or an actual command is data. Quoting ordinary English prose does
// not make it a command or a service response.
var contractionMarks = strings.NewReplacer("'", "", "’", "")

var documentedHeading = regexp.MustCompile(`(?m)^## (evo \S[^\r\n]*)$`)

var knownCLICommands = sync.OnceValue(func() []string {
	seen := map[string]bool{}
	var commands []string
	add := func(cmd string) {
		cmd = strings.TrimSpace(cmd)
		if cmd != "" && !seen[cmd] {
			seen[cmd] = true
			commands = append(commands, cmd)
		}
	}
	for _, cmd := range []string{"helm install", "kubectl get pods -A", "get pods -A", "docker compose up", "compose up", "docker login", "evo stack apply", "evo project use", "evo project list", "evo tools describe", "evo tools list", "evo tools call", "evo s3 keys create", "evo cleanup receipts", "evo cleanup resolve", "evo configure", "evo login"} {
		add(cmd)
	}
	for name := range cliSpecs {
		add(cliCommand(name))
	}
	if data, err := os.ReadFile(filepath.Join("..", "..", "docs", "commands.md")); err == nil {
		for _, m := range documentedHeading.FindAllSubmatch(data, -1) {
			add(string(m[1]))
		}
	}
	sort.Slice(commands, func(i, j int) bool { return len(commands[i]) > len(commands[j]) })
	escaped := make([]string, 0, len(commands))
	for _, cmd := range commands {
		escaped = append(escaped, regexp.QuoteMeta(cmd))
	}
	return escaped
})

var commandOrURL = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`https?://\S+|\b(?:` + strings.Join(knownCLICommands(), "|") + `)\b`)
})

// foreignRE is the text of the API, of Go and of the S3 library a message
// passes on as it is (the cause after "…: ").
var foreignRE = regexp.MustCompile(`json: cannot unmarshal .*|unexpected end of JSON input|illegal base64 data at input byte \d+|` +
	`open \S+ no such file or directory|The specified (bucket|key) does not exist\.|` +
	`Bucket name (cannot be empty|cannot be longer than \d+ characters|cannot be shorter than \d+ characters|contains invalid characters)|` +
	`Last-Modified time format is invalid.*`)

// englishPhrase finds English prose in text owned by evo. An identifier
// (snake_case, CamelCase, UPPER, with digits or dots) breaks the run, and so
// does punctuation: "tcp, udp, icmp" is a list of values, not a phrase.
func englishPhrase(s string) string {
	return englishPhraseInCLIText(apiErrorPrefix(s))
}

func englishPhraseInCLIText(s string) string {
	s = apiProductName.ReplaceAllString(s, " · ")
	s = foreignRE.ReplaceAllString(s, " · ")
	var invalidCmd string
	s, invalidCmd = stripEmbeddedDocEvoCommands(s)
	if invalidCmd != "" {
		return invalidCmd
	}
	s = commandOrURL().ReplaceAllString(s, " · ")
	var run []string
	for _, tok := range strings.Fields(s) {
		core := strings.TrimLeft(tok, "<([{«\"'`")
		if core != tok {
			run = nil
		}
		trimmed := strings.TrimRight(core, ">,.;:!?)]}…»\"'`")
		if plainWord(contractionMarks.Replace(trimmed)) {
			run = append(run, trimmed)
			if len(run) >= 2 {
				return strings.Join(run, " ")
			}
		} else {
			run = nil
		}
		if trimmed != core {
			run = nil
		}
	}
	for _, seg := range strings.Split(s, ": ") {
		// A generic heading does not localize a one-word diagnosis. Ignore
		// identifiers and status codes; inspect only the human-readable words.
		for _, heading := range []string{"Ошибка ", "Сбой "} {
			if rest, ok := strings.CutPrefix(seg, heading); ok && !hasCyrillic(rest) {
				for _, word := range strings.Fields(rest) {
					if plainWord(word) {
						return word
					}
				}
			}
		}
	}

	return ""
}

// apiErrorEnglishLeft are the tools whose API_ERROR still starts with
// English words of evo in the Russian CLI (1.3.1; prefixes left are from
// service clients — part 2 of englishWraps). The list only shrinks: a
// tool not here fails the test, and so does a line whose tool answers
// in Russian.
var apiErrorEnglishLeft = map[string]bool{}

// successEnglishLeft is what a success or an answer «under way» still says
// in English in the Russian CLI: «tool field» → why it waits. The CLI's
// table shows these fields as they are (release plan 1.9, «Язык CLI в
// успешных ответах…»); the walk found them when it first read successes.
// The list only shrinks: a line whose text speaks Russian fails the test.
// Closes by 1.9 (owner's decision 14.11: the whole translation in 1.9,
// line «Язык CLI: весь перевод — в 1.9»).
var successEnglishLeft = map[string]string{}

// A service/status marker or a raw response body starts a verbatim quote.
// The transport's localized status phrase is itself evo text; only the
// body following it is exempt from the language check.
var cloudSegment = regexp.MustCompile(`^(?:[\w.-]+ API \d{3}|HTTP \d{3})$`)

// Registered product names occur verbatim in localized CLI output.
var apiProductName = regexp.MustCompile(`\b(?:Managed Kubernetes|Container Apps?|Kafka|Redis|Certificate Manager|Let's Encrypt|Object Storage|Evolution DNS)\b`)
var serviceLabel = regexp.MustCompile(`^(?:Organization|[A-Z][A-Z0-9._-]+|[a-z][a-z0-9._-]*) API$`)
var requestIDSuffix = regexp.MustCompile(requestIDNamed.String() + "$")
var transportStatus = regexp.MustCompile(`^API (?:returned status \d{3}(?: after \d+ retries)?|вернул статус \d{3}(?: после \d+ повторов)?)$`)

func apiErrorPrefix(msg string) string {
	prefix, _ := splitAPIErrorPrefix(msg, msg, true)
	return prefix
}

// Return the length of one complete, possibly nested guillemet quote.
func guillemetQuoteLen(msg string) int {
	if !strings.HasPrefix(msg, "«") {
		return 0
	}
	depth := 0
	for i, r := range msg {
		switch r {
		case '«':
			depth++
		case '»':
			depth--
			if depth == 0 {
				return i + len("»")
			}
		}
	}
	return 0
}

func isCloudQuote(s string) bool {
	return s != "" && guillemetQuoteLen(s) == len(s)
}

var argumentQuoteStart = regexp.MustCompile(`«|"(?:[^"\\]|\\.)*"`)

func nextArgumentQuote(s string) (int, int) {
	for offset := 0; offset < len(s); {
		match := argumentQuoteStart.FindStringIndex(s[offset:])
		if match == nil {
			break
		}
		start, end := offset+match[0], offset+match[1]
		if s[start] == '"' {
			return start, end
		}
		if n := guillemetQuoteLen(s[start:]); n > 0 {
			return start, start + n
		}
		offset = end
	}
	return -1, -1
}

// Colons inside quoted prose or data do not introduce a service response.
func cutErrorSegment(s string) (string, string, bool) {
	for offset := 0; ; {
		before, rest, more := strings.Cut(s[offset:], ": ")
		if !more {
			return s, "", false
		}
		start, end := nextArgumentQuote(s[offset:])
		if start < 0 || start > len(before) {
			return s[:offset+len(before)], rest, true
		}
		offset += end
	}
}

// visible has the same byte offsets as msg, with echoed arguments blanked.
// Only visible text can introduce a status marker. Check the original
// response for JSON and service quotes since blanking could alter their syntax.
// When allowCloud is false (strictly local error reasons such as USAGE or
// COMPOSE_INVALID), HTTP/API status markers and cloud quotes never truncate
// the error text; only recognized Go/stdlib library errors (foreignRE) stop
// the scan.
func splitAPIErrorPrefix(msg, visible string, allowCloud bool) (string, bool) {
	hasCloud := false
	if allowCloud {
		// withRequestID appends this metadata to the final response body.
		trimmed := requestIDSuffix.ReplaceAllString(msg, "")
		hasCloud = trimmed != msg
		msg = trimmed
		visible = visible[:len(trimmed)]
	}
	var own []string
	for {
		seg, rest, more := cutErrorSegment(visible)
		seg = strings.TrimSpace(seg)
		// Some clients return an unwrapped SDK or Go error. Recognize
		// its complete text, without relying on the first letter.
		quotedBody := allowCloud && len(own) == 0 && isCloudQuote(msg)
		rawJSON := allowCloud && (strings.HasPrefix(msg, "{") || strings.HasPrefix(msg, "[")) && json.Valid([]byte(msg))
		libraryError := msg == io.EOF.Error() || msg == context.DeadlineExceeded.Error() || msg == context.Canceled.Error() || msg == "Object name cannot be empty" ||
			(msg != "" && foreignRE.FindString(msg) == msg)
		if (allowCloud && cloudSegment.MatchString(seg)) || rawJSON || quotedBody || libraryError {
			if allowCloud {
				hasCloud = true
			}
			break
		}
		// A nested CLIError code or a service name may precede more
		// text written by evo. Skip the label but keep checking its tail.
		if allowCloud && serviceLabel.MatchString(seg) {
			hasCloud = true
		} else if !clerrors.IsCode(seg) {
			own = append(own, seg)
		}
		originalRest := msg[len(visible)-len(rest):]
		quotedReply := allowCloud && (strings.HasSuffix(seg, "Ответ облака") || seg == "Сервис ответил" || strings.HasSuffix(seg, "Cloud response")) && isCloudQuote(originalRest)
		if quotedReply || (allowCloud && transportStatus.MatchString(seg)) {
			hasCloud = true
			break
		}
		if !more {
			break
		}
		msg, visible = originalRest, rest
	}
	return strings.Join(own, ": "), hasCloud
}

// isAllowedProductSegment reports whether seg consists solely of registered
// product names (e.g. "Container Apps", "Managed Kubernetes") and punctuation,
// with no untranslated English prose of its own.
func isAllowedProductSegment(seg string) bool {
	stripped := apiProductName.ReplaceAllString(seg, "")
	for _, r := range stripped {
		if !unicode.IsPunct(r) && !unicode.IsSpace(r) {
			return false
		}
	}
	return stripped != seg
}

// apiLanguageIssue checks the words surrounding a service response. Dropping
// the whole message at an HTTP marker must not turn a missing Russian frame
// into a successful check.
func apiLanguageIssue(lang, prefix string) string {
	if lang == i18n.RU {
		if !hasCyrillic(prefix) {
			if seg := latinSegment(prefix); seg != "" {
				return seg
			}
			return "missing Russian context"
		}
		return latinSegment(prefix)
	}
	if hasCyrillic(prefix) {
		return "cyrillic"
	}
	return ""
}

// latinSegment finds a wholly untranslated segment («create zone») or an
// English phrase left inside the Russian text that introduces a service quote.
func latinSegment(prefix string) string {
	if strings.TrimSpace(prefix) == "" {
		return ""
	}
	frameHasCyrillic := hasCyrillic(prefix)
	for rest := prefix; rest != ""; {
		var seg string
		seg, rest, _ = cutErrorSegment(rest)
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if !hasCyrillic(seg) {
			if frameHasCyrillic && isAllowedProductSegment(seg) {
				continue
			}
			return seg
		}
		if phrase := englishPhraseInCLIText(seg); phrase != "" {
			return phrase
		}
	}
	return ""
}

func plainWord(w string) bool {
	if w == "" {
		return false
	}
	for i, r := range w {
		if r > unicode.MaxASCII || !unicode.IsLetter(r) {
			return false
		}
		if i > 0 && unicode.IsUpper(r) { // CamelCase, UPPER
			return false
		}
	}
	return true
}

var cliArgToken = regexp.MustCompile(`^(?:--?[A-Za-z0-9][A-Za-z0-9_-]*(?:=\S+)?|<[A-Za-z0-9_|.-]+>|[A-Za-z0-9][A-Za-z0-9._:,/=-]*)$`)

type docCmdSpec struct {
	runnable       bool
	minPos         int
	maxPos         int               // -1 means unlimited
	longFlags      map[string]string // long flag name -> pflag value type ("bool", "int", "string", ...)
	shortFlags     map[string]string // 1-char shorthand -> pflag value type
	inheritedLong  map[string]string // inherited long flags (from parent commands)
	inheritedShort map[string]string // inherited 1-char shorthands
}

var (
	docSectionSplit = regexp.MustCompile(`(?m)^## (evo[^\r\n]*)\r?\n`)
	docOptionsBlock = regexp.MustCompile("(?s)### Options([^\\n]*)\\n\\n```\\n(.*?)\\n```")
	docOptionLine   = regexp.MustCompile(`^\s*(?:(-[A-Za-z0-9]),\s*)?--([A-Za-z0-9_-]+)(?:\s+(\S+))?\s{2,}`)
)

func arityFromDocUse(cmdPath, useLine string) (minPos, maxPos int) {
	rest := strings.TrimSpace(strings.TrimPrefix(useLine, cmdPath))
	if rest == "" {
		return 0, 0
	}
	fields := strings.Fields(rest)
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "[flags]" || f == "[command]" || f == "[commands]":
			continue
		case strings.HasPrefix(f, "--") || strings.HasPrefix(f, "-"):
			if !strings.Contains(f, "=") && i+1 < len(fields) && strings.HasPrefix(fields[i+1], "<") {
				i++
			}
			continue
		case strings.Contains(f, "..."):
			if strings.HasPrefix(f, "[") {
				return minPos, -1
			}
			return minPos + 1, -1
		case strings.HasPrefix(f, "["):
			maxPos++
		default:
			minPos++
			maxPos++
		}
	}
	return minPos, maxPos
}

var documentedCommandSpecs = sync.OnceValue(func() map[string]docCmdSpec {
	specs := map[string]docCmdSpec{}
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "commands.md"))
	if err != nil {
		return specs
	}
	src := strings.ReplaceAll(string(data), "\r\n", "\n")
	matches := docSectionSplit.FindAllStringSubmatchIndex(src, -1)
	for idx, m := range matches {
		name := strings.TrimSpace(src[m[2]:m[3]])
		bodyStart := m[1]
		bodyEnd := len(src)
		if idx+1 < len(matches) {
			bodyEnd = matches[idx+1][0]
		}
		body := src[bodyStart:bodyEnd]
		hasChild := strings.Contains(body, "* ["+name+" ")
		runnable := name != "evo" && !(hasChild && !strings.Contains(body, "### Synopsis"))

		minPos, maxPos := 0, 0
		useRe := regexp.MustCompile("(?m)```\\n(" + regexp.QuoteMeta(name) + "(?: [^\\n]*)?)\\n```")
		if um := useRe.FindStringSubmatch(body); um != nil {
			minPos, maxPos = arityFromDocUse(name, um[1])
		}
		longFlags := map[string]string{"help": "bool"}
		shortFlags := map[string]string{"h": "bool"}
		inheritedLong := map[string]string{"help": "bool"}
		inheritedShort := map[string]string{"h": "bool"}
		for _, om := range docOptionsBlock.FindAllStringSubmatch(body, -1) {
			isInherited := strings.Contains(om[1], "inherited")
			for _, line := range strings.Split(om[2], "\n") {
				if fm := docOptionLine.FindStringSubmatch(line); fm != nil {
					valType := fm[3]
					if valType == "" {
						valType = "bool"
					}
					longFlags[fm[2]] = valType
					if isInherited {
						inheritedLong[fm[2]] = valType
					}
					if fm[1] != "" {
						sh := strings.TrimPrefix(fm[1], "-")
						shortFlags[sh] = valType
						if isInherited {
							inheritedShort[sh] = valType
						}
					}
				}
			}
		}
		specs[name] = docCmdSpec{
			runnable:       runnable,
			minPos:         minPos,
			maxPos:         maxPos,
			longFlags:      longFlags,
			shortFlags:     shortFlags,
			inheritedLong:  inheritedLong,
			inheritedShort: inheritedShort,
		}
	}
	return specs
})

func tokenizeSimpleShell(s string) ([]string, bool) {
	var out []string
	var b strings.Builder
	inSingle, inDouble := false, false
	hasToken := false
	flush := func() {
		if hasToken {
			out = append(out, b.String())
			b.Reset()
			hasToken = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
			hasToken = true
		case c == '"' && !inSingle:
			inDouble = !inDouble
			hasToken = true
		case c == '<' && !inSingle && !inDouble:
			if j := strings.IndexByte(s[i:], '>'); j >= 0 {
				b.WriteString(s[i : i+j+1])
				hasToken = true
				i += j
				continue
			}
			b.WriteByte(c)
			hasToken = true
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			flush()
		default:
			b.WriteByte(c)
			hasToken = true
		}
	}
	if inSingle || inDouble {
		return nil, false
	}
	flush()
	return out, true
}

func validDocFlagValue(flagType, val string) bool {
	if val == "" || !cliArgToken.MatchString(val) {
		return false
	}
	switch flagType {
	case "bool", "boolSlice":
		_, err := strconv.ParseBool(val)
		return err == nil
	case "int", "int32", "int64", "count":
		_, err := strconv.ParseInt(val, 0, 64)
		return err == nil
	case "uint", "uint32", "uint64":
		_, err := strconv.ParseUint(val, 0, 64)
		return err == nil
	case "float32", "float64":
		_, err := strconv.ParseFloat(val, 64)
		return err == nil
	default:
		return true
	}
}

func lookupDocFlag(spec docCmdSpec, name string, isLong bool) (string, bool) {
	if name == "" {
		return "", false
	}
	if isLong {
		t, ok := spec.longFlags[name]
		return t, ok
	}
	if len(name) != 1 {
		return "", false
	}
	t, ok := spec.shortFlags[name]
	return t, ok
}

func isInheritedDocFlag(spec docCmdSpec, name string, isLong bool) bool {
	if name == "" {
		return false
	}
	if isLong {
		_, ok := spec.inheritedLong[name]
		return ok
	}
	if len(name) != 1 {
		return false
	}
	_, ok := spec.inheritedShort[name]
	return ok
}

func isDocFlagToken(s string) bool {
	return len(s) >= 2 && s[0] == '-' && s != "--"
}

func isValidDocEvoCommand(s string) bool {
	if strings.ContainsAny(s, ";|&\r\n") {
		return false
	}
	toks, ok := tokenizeSimpleShell(s)
	if !ok || len(toks) < 2 || toks[0] != "evo" {
		return false
	}
	specs := documentedCommandSpecs()
	cmdPath := "evo"
	spec, ok := specs[cmdPath]
	if !ok {
		return false
	}
	var pos []string
	type usedDocFlag struct {
		name   string
		isLong bool
	}
	var usedFlags []usedDocFlag
	restMode := false
	sawHelp := false
	argv := toks[1:]
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			for _, p := range argv[i+1:] {
				if !cliArgToken.MatchString(p) {
					return false
				}
				pos = append(pos, p)
			}
			break
		}
		if !restMode && isDocFlagToken(a) {
			if strings.HasPrefix(a, "---") {
				return false
			}
			isLong := strings.HasPrefix(a, "--")
			trimmedFlag := strings.TrimPrefix(a, "--")
			if !isLong {
				trimmedFlag = strings.TrimPrefix(a, "-")
			}
			name, val, hasVal := strings.Cut(trimmedFlag, "=")
			if name == "" || (!isLong && len(name) != 1) {
				return false
			}
			if (isLong && name == "help") || (!isLong && name == "h") {
				helpVal := true
				if hasVal {
					var err error
					helpVal, err = strconv.ParseBool(val)
					if err != nil {
						return false
					}
				}
				sawHelp = helpVal
				continue
			}
			flagType, exists := lookupDocFlag(spec, name, isLong)
			if !exists {
				return false
			}
			usedFlags = append(usedFlags, usedDocFlag{name: name, isLong: isLong})
			if hasVal {
				if !validDocFlagValue(flagType, val) {
					return false
				}
				continue
			}
			if flagType != "bool" {
				if i+1 >= len(argv) || !validDocFlagValue(flagType, argv[i+1]) {
					return false
				}
				i++
			}
			continue
		}
		if !restMode && len(pos) == 0 {
			candidate := cmdPath + " " + a
			if subSpec, exists := specs[candidate]; exists {
				// Any flag passed before a subcommand must be inherited by that
				// subcommand; local flags of an ancestor (such as root --version)
				// are rejected on subcommands.
				for _, uf := range usedFlags {
					if !isInheritedDocFlag(subSpec, uf.name, uf.isLong) {
						return false
					}
				}
				cmdPath = candidate
				spec = subSpec
				continue
			}
		}
		if !cliArgToken.MatchString(a) {
			return false
		}
		pos = append(pos, a)
		if spec.maxPos < 0 {
			restMode = true
		}
	}
	if cmdPath == "evo" {
		return false
	}
	for _, uf := range usedFlags {
		if _, ok := lookupDocFlag(spec, uf.name, uf.isLong); !ok {
			return false
		}
	}
	if sawHelp {
		return len(pos) == 0 || (len(pos) >= spec.minPos && (spec.maxPos < 0 || len(pos) <= spec.maxPos))
	}
	if !spec.runnable {
		return false
	}
	return len(pos) >= spec.minPos && (spec.maxPos < 0 || len(pos) <= spec.maxPos)
}

type docTokenSpan struct {
	text  string
	start int
	end   int
}

func scanEmbeddedDocEvoSpan(s string, start int) []docTokenSpan {
	var closeDelim byte
	if start > 0 {
		switch s[start-1] {
		case '`', '\'', '"':
			closeDelim = s[start-1]
		case '(':
			closeDelim = ')'
		}
	}
	var toks []docTokenSpan
	i := start
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || strings.ContainsRune(";|&;\r\n", rune(s[i])) {
			break
		}
		if closeDelim != 0 && s[i] == closeDelim {
			break
		}
		if closeDelim == 0 && s[i] == '(' {
			break
		}
		tokStart := i
		inSingle, inDouble := false, false
		for i < len(s) {
			c := s[i]
			if !inSingle && !inDouble {
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '|' || c == '&' {
					break
				}
				if closeDelim != 0 && c == closeDelim {
					break
				}
				if c == '<' {
					if j := strings.IndexByte(s[i:], '>'); j >= 0 {
						i += j + 1
						continue
					}
				}
			}
			if c == '\'' && !inDouble {
				inSingle = !inSingle
			} else if c == '"' && !inSingle {
				inDouble = !inDouble
			}
			i++
		}
		raw := s[tokStart:i]
		if raw == "" || hasCyrillic(raw) || raw == "—" || raw == "–" {
			break
		}
		trimmed := strings.TrimRight(raw, ".,;:!?)»—–")
		if closeDelim != 0 {
			trimmed = strings.TrimRight(trimmed, string(closeDelim))
		}
		if trimmed == "" {
			break
		}
		toks = append(toks, docTokenSpan{text: trimmed, start: tokStart, end: tokStart + len(trimmed)})
		if len(trimmed) < len(raw) {
			break
		}
	}
	return toks
}

func isDocWordBoundaryBefore(s string, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := s[idx-1]
	return !((prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' || prev == '-' || prev == '/' || prev == '.')
}

func isDocPathPrefix(toks []docTokenSpan) bool {
	if len(toks) < 2 || toks[0].text != "evo" {
		return false
	}
	_, ok := documentedCommandSpecs()["evo "+toks[1].text]
	return ok
}

func isBareDocCommandPath(toks []docTokenSpan) bool {
	if len(toks) < 2 || toks[0].text != "evo" {
		return false
	}
	parts := make([]string, len(toks))
	for i, tk := range toks {
		parts[i] = tk.text
	}
	joined := strings.Join(parts, " ")
	if joined == "evo s3 keys create" {
		return true
	}
	_, ok := documentedCommandSpecs()[joined]
	return ok
}

// stripEmbeddedDocEvoCommands validates embedded `evo ...` invocations inside
// Russian prose against docs/commands.md using the same rules as standalone
// command hints. Invalid invocations are rejected as a whole without
// truncating to a valid prefix.
func stripEmbeddedDocEvoCommands(s string) (string, string) {
	var out strings.Builder
	pos := 0
	for pos < len(s) {
		rel := strings.Index(s[pos:], "evo")
		if rel < 0 {
			out.WriteString(s[pos:])
			break
		}
		idx := pos + rel
		afterEvo := idx + len("evo")
		if !isDocWordBoundaryBefore(s, idx) || afterEvo >= len(s) || (s[afterEvo] != ' ' && s[afterEvo] != '\t') {
			out.WriteString(s[pos:afterEvo])
			pos = afterEvo
			continue
		}
		toks := scanEmbeddedDocEvoSpan(s, idx)
		if len(toks) < 2 || toks[0].text != "evo" {
			out.WriteString(s[pos:afterEvo])
			pos = afterEvo
			continue
		}
		parts := make([]string, len(toks))
		for j, tk := range toks {
			parts[j] = tk.text
		}
		fullCmd := strings.Join(parts, " ")
		if isValidDocEvoCommand(fullCmd) || isBareDocCommandPath(toks) ||
			(len(toks) == 2 && (toks[1].text == "--help" || toks[1].text == "-h" || toks[1].text == "--version")) {
			out.WriteString(s[pos:idx])
			out.WriteString(" · ")
			pos = toks[len(toks)-1].end
			continue
		}
		if isDocFlagToken(toks[1].text) || isDocPathPrefix(toks) {
			return "", s[toks[0].start:toks[len(toks)-1].end]
		}
		out.WriteString(s[pos:afterEvo])
		pos = afterEvo
	}
	return out.String(), ""
}

func isValidHTTPURL(s string) bool {
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Host == "" {
		return false
	}
	if _, err := url.QueryUnescape(u.RawQuery); err != nil {
		return false
	}
	if u.RawPath != "" {
		if _, err := url.PathUnescape(u.RawPath); err != nil {
			return false
		}
	}
	if u.RawFragment != "" {
		if _, err := url.PathUnescape(u.RawFragment); err != nil {
			return false
		}
	}
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		if _, err := url.PathUnescape(s[idx+1:]); err != nil {
			return false
		}
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return true
		}
	}
	return false
}

func isVerbatimCommandOrURL(s string) bool {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimRight(trimmed, ".,;")
	trimmed = strings.TrimSpace(trimmed)
	for _, pair := range [][2]string{{"`", "`"}, {"'", "'"}, {"\"", "\""}, {"«", "»"}, {"(", ")"}} {
		if strings.HasPrefix(trimmed, pair[0]) && strings.HasSuffix(trimmed, pair[1]) && len(trimmed) >= len(pair[0])+len(pair[1]) {
			trimmed = strings.TrimSpace(trimmed[len(pair[0]) : len(trimmed)-len(pair[1])])
		}
	}
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return isValidHTTPURL(trimmed)
	}
	switch trimmed {
	case "helm install", "kubectl get pods -A", "get pods -A", "docker compose up", "compose up", "docker login":
		return true
	}
	if strings.HasPrefix(trimmed, "evo ") {
		return isValidDocEvoCommand(trimmed)
	}
	return false
}

func TestQA11_CloudSegment(t *testing.T) {
	for _, tc := range []struct {
		seg  string
		want bool
	}{
		{"dns API 500", true},
		{"container-apps API 499", true},
		{"artifact-registry API 502", true},
		{"HTTP 500", true},
		{"HTTP 499", true},
		{"Request failed", false},
		{"Failed", false},
		{"Cannot load example", false},
		{"Instance type by resources not found", false},
		{"Object name cannot be empty", false},
		{"Ошибка Request failed", false},
		{"Ошибка: Request failed", false},
		{"Request failed: ошибка", false},
		{"«Request failed»", false},
		{`{"error":"refused"}`, false},
		{"API_ERROR", false},
		{"Organization API", false},
		{"API returned status 500", false},
	} {
		if got := cloudSegment.MatchString(tc.seg); got != tc.want {
			t.Errorf("cloudSegment.MatchString(%q) = %v, want %v", tc.seg, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name, reason, msg, want string
	}{
		{"bare-request-failed", clerrors.CodeAPIError, "Request failed", "Request failed"},
		{"request-failed-before-http", clerrors.CodeAPIError, "Request failed: HTTP 500: fixture", "Request failed"},
		{"cyrillic-space-request-failed", clerrors.CodeUsage, "Ошибка Request failed", "Request failed"},
		{"cyrillic-colon-request-failed", clerrors.CodeAPIError, "Ошибка: Request failed", "Request failed"},
		{"request-failed-colon-cyrillic", clerrors.CodeAPIError, "Request failed: не удалось прочитать", "Request failed"},
		{"cyrillic-angle-request-failed", clerrors.CodeAPIError, "Ошибка <Request failed>: HTTP 500: fixture", "Request failed"},
		{"english-verb-api-label", clerrors.CodeAPIError, "Request API: Ошибка: HTTP 500: fixture", "Request API"},
		{"bare-guillemet-quote", clerrors.CodeAPIError, "«Request failed»", "missing Russian context"},
		{"bare-english-cloud-text", clerrors.CodeNotFound, "Instance type by resources not found", "missing Russian context"},
		{"unquoted-cloud-reply-after-frame", clerrors.CodeAPIError, "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: Instance type by resources not found", "Instance type by resources not found"},
		{"quoted-cloud-reply-in-ru-frame", clerrors.CodeAPIError, "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: «Instance type by resources not found»", ""},
		{"wrapped-quoted-cloud-reply-in-ru-frame", clerrors.CodeAPIError, "список DNS-записей: Cloud.ru отклонил запрос (dns API 500). Ответ облака: «Request failed»", ""},
		{"quoted-service-reply-in-ru-frame", clerrors.CodeAPIError, "Сервис ответил: «Request failed»", ""},
		{"single-word-english-segment-compose", clerrors.CodeComposeInvalid, "Failed: в compose-файле ошибка YAML", "Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerLanguageIssue(i18n.RU, tc.reason, "error", tc.msg, nil); got != tc.want {
				t.Errorf("RU/%s %q: got %q, want %q", tc.reason, tc.msg, got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, hint, want string
	}{
		{"command-only-hint", "evo login", ""},
		{"command-with-arg-hint", "evo vm get my-vm", ""},
		{"command-with-check-vm-name-hint", "evo vm get check", ""},
		{"command-with-flag-and-arg-hint", "evo vm get web --json", ""},
		{"command-with-bool-flag-true-hint", "evo vm get web --json=true", ""},
		{"command-with-bool-flag-false-hint", "evo vm get web --json=false", ""},
		{"command-with-global-flag-before-subcommand-hint", "evo --json vm get web", ""},
		{"command-with-profile-flag-space-value-hint", "evo --profile default version", ""},
		{"command-with-root-local-version-flag-rejected", "evo --version vm get web", "evo --version vm get web"},
		{"command-with-double-dash-h-flag-rejected", "evo --h vm get expired", "evo --h vm get expired"},
		{"command-with-help-false-missing-arg-rejected", "evo --json vm get --help=false", "evo --json vm get --help=false"},
		{"command-with-invalid-bool-flag-value-rejected", "evo vm get web --json=expired", "evo vm get web --json=expired"},
		{"command-with-unknown-flag-rejected", "evo vm get web --format json", "evo vm get web --format json"},
		{"command-with-numeric-long-flag-rejected", "evo vm get --0", "evo vm get --0"},
		{"command-with-numeric-short-flag-rejected", "evo vm get -0", "evo vm get -0"},
		{"command-with-empty-quoted-arg-rejected", `evo vm get "" web`, `evo vm get "" web`},
		{"ru-hint-with-backtick-extra-arg-rejected", "Выполните `evo vm get web extra`", "evo vm get web extra"},
		{"ru-hint-with-bare-extra-arg-rejected", "Выполните evo vm get web extra", "evo vm get web extra"},
		{"ru-hint-with-numeric-long-flag-rejected", "Выполните evo vm get --0", "evo vm get --0"},
		{"ru-hint-with-numeric-short-flag-rejected", "Выполните evo vm get -0", "evo vm get -0"},
		{"ru-hint-with-empty-quoted-arg-rejected", "Выполните `evo vm get \"\" web`", `evo vm get "" web`},
		{"bare-https-scheme-hint-rejected", "https://", "missing Russian context"},
		{"bare-http-scheme-hint-rejected", "http://", "missing Russian context"},
		{"https-empty-host-port-hint-rejected", "https://:8080", "missing Russian context"},
		{"https-invalid-query-escape-hint-rejected", "https://console.cloud.ru/?q=%ZZ", "missing Russian context"},
		{"https-invalid-path-escape-hint-rejected", "https://console.cloud.ru/%ZZ", "missing Russian context"},
		{"https-invalid-fragment-escape-hint-rejected", "https://console.cloud.ru/#%ZZ", "missing Russian context"},
		{"valid-https-url-hint-allowed", "https://console.cloud.ru", ""},
		{"valid-https-url-escaped-query-hint-allowed", "https://console.cloud.ru/?q=%20#sec%201", ""},
		{"ru-hint-with-invalid-bool-flag-command-rejected", "Выполните evo --json=expired vm get web", "evo --json=expired vm get web"},
		{"ru-hint-with-root-local-version-flag-rejected", "Выполните evo --version vm get web", "evo --version vm get web"},
		{"ru-hint-with-double-dash-h-rejected", "Выполните evo --h vm get expired", "evo --h vm get expired"},
		{"ru-hint-with-help-false-missing-arg-rejected", "Выполните evo --json vm get --help=false", "evo --json vm get --help=false"},
		{"ru-hint-with-profile-space-value-allowed", "Выполните evo --profile default version", ""},
		{"ru-hint-with-profile-equals-value-allowed", "Выполните evo --profile=default version", ""},
		{"command-from-docs-ar-hint", "evo ar get my-registry", ""},
		{"quoted-command-only-hint", "`evo vm list`.", ""},
		{"empty-hint-rejected", "", "missing Russian context"},
		{"whitespace-hint-rejected", "   ", "missing Russian context"},
		{"call-tools-prose-hint", "call tools", "call tools"},
		{"command-no-args-with-extra-word-expired", "evo login expired", "evo login expired"},
		{"command-followed-by-prose-hint", "evo login failed", "evo login failed"},
		{"command-followed-by-two-word-prose-hint", "evo login and retry", "evo login and retry"},
		{"english-phrase-hint", "Request failed", "Request failed"},
		{"single-word-english-hint", "Retry!", "missing Russian context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerLanguageIssue(i18n.RU, clerrors.CodeAuthFailed, "hint", tc.hint, nil); got != tc.want {
				t.Errorf("RU hint %q: got %q, want %q", tc.hint, got, tc.want)
			}
		})
	}
	if got := answerLanguageIssue(i18n.EN, clerrors.CodeUsage, "hint", "   ", nil); got == "" {
		t.Error("EN whitespace-only hint must fail")
	}
}

func TestQA11_APIErrorLanguageBoundary(t *testing.T) {
	for _, tc := range []struct{ message, wantEnglish string }{
		{"Cannot load example: HTTP 500: fixture", "Cannot load example"},
		{"cannot load example: HTTP 500: fixture", "cannot load example"},
		{"Не удалось загрузить: Cannot load example: dns API 500: fixture", "Cannot load example"},
		{"[evo] Cannot load example: HTTP 500: fixture", "[evo] Cannot load example"},
		{`Не удалось прочитать: {"message": "Cannot load example"}`, ""},
		{`Не удалось прочитать: {"error":"refused"} (X-Request-Id example)`, ""},
		{"Organization API: Cannot load example: HTTP 500: fixture", "Cannot load example"},
		{"Не удалось прочитать ответ: EOF", ""},
		{"API_ERROR: Cannot load example: HTTP 500: fixture", "Cannot load example"},
		{"API returned status 500: fixture", "API returned status 500"},
		{"API returned unexpected format: HTTP 500: fixture", "API returned unexpected format"},
		{"Не удалось загрузить пример: HTTP 500: Cannot load example", ""},
		{"Не удалось загрузить пример: dns API 500: Cannot load example", ""},
		{"Не удалось загрузить пример: API вернул статус 500: Cannot load example", ""},
		{"Не удалось прочитать объект: Object name cannot be empty", ""},
		{"Не удалось прочитать объект: Object name cannot be shown", "Object name cannot be shown"},
	} {
		if got := latinSegment(apiErrorPrefix(tc.message)); got != tc.wantEnglish {
			t.Errorf("English in API error %q = %q, want %q", tc.message, got, tc.wantEnglish)
		}
	}
}

func TestQA11_APIErrorFrame(t *testing.T) {
	const bare = "HTTP 500: Cannot load example"
	for _, tc := range []struct{ name, lang, msg, want string }{
		{"bare-ru", i18n.RU, bare, "missing Russian context"},
		{"bare-en", i18n.EN, bare, ""},
		{"status-code", i18n.RU, "Ошибка HTTP 503: HTTP 503: Request failed", ""},
		{"resource-name", i18n.RU, "Ошибка «Blue Rocket»: HTTP 503: Request failed", ""},
		{"service-diagnostic", i18n.RU, "Сервис отклонил запрос: HTTP 500: 'cannot delete resource now'", ""},
		{"go-context", i18n.RU, "Не удалось дочитать ответ: context deadline exceeded", ""},
		{"after-go-context", i18n.RU, "Не удалось дочитать ответ: context deadline exceeded: Retry now", "context deadline exceeded"},
		{"framed-ru", i18n.RU, "Не удалось загрузить пример: " + bare, ""},
		{"english-ru", i18n.RU, "Cannot load example: " + bare, "Cannot load example"},
		{"lowercase-ru", i18n.RU, "cannot load example: " + bare, "cannot load example"},
		{"mixed-ru", i18n.RU, "Ошибка Cannot load example: " + bare, "Cannot load"},
		{"untranslated", i18n.RU, "Request failed: HTTP 500: fixture", "Request failed"},
		{"mixed-short", i18n.RU, "Ошибка Request failed: HTTP 500: fixture", "Request failed"},
		{"product-name", i18n.RU, "Каталог Managed Kubernetes не прочитан: " + bare, ""},
		{"product-name-and-english", i18n.RU, "Каталог Managed Kubernetes Request failed: " + bare, "Request failed"},
		{"http-body", i18n.RU, "Не удалось выполнить запрос: HTTP 500: Request failed", ""},
		{"service-quote", i18n.RU, "Сервис ответил: «Request failed»", ""},
		{"nested-service-quote", i18n.RU, "Сервис ответил: «Request failed: «user data»: fixture»", ""},
		{"service-declined-quote", i18n.RU, "Сервис отклонил запрос. Ответ облака: «Request failed»", ""},
		{"bare-quote", i18n.RU, "«Request failed»", "missing Russian context"},
		{"quoted-ru", i18n.RU, "Cloud.ru отклонил запрос (test API 500). Ответ облака: «Cannot load example»", ""},
		{"quoted-ca499-ru", i18n.RU, "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: «Instance type by resources not found»", ""},
		{"english-frame-quoted-ru", i18n.RU, "Request failed. Ответ облака: «Cannot load example»", "Request failed"},
		{"mixed-frame-quoted-ru", i18n.RU, "Ошибка Request failed: Ответ облака: «fixture»", "Request failed"},
		{"punctuation-only-segment", i18n.RU, "Ошибка: ???: HTTP 500: fixture", "???"},
		{"product-and-symbol", i18n.RU, "Ошибка: Redis ☀: HTTP 500: fixture", "Redis ☀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Read the same error field a caller receives from an API_ERROR.
			var response struct{ Error, Reason string }
			if err := json.Unmarshal([]byte(errResult(clerrors.New(clerrors.CodeAPIError, tc.msg, ""))), &response); err != nil {
				t.Fatal(err)
			}
			got := answerLanguageIssue(tc.lang, response.Reason, "error", response.Error, map[string]any{"name": "Blue Rocket"})
			if response.Reason != clerrors.CodeAPIError || got != tc.want {
				t.Errorf("%s/%s %q: got %q, want %q", tc.lang, response.Reason, response.Error, got, tc.want)
			}
			t.Logf("%s/%s %q: finding=%q", tc.lang, response.Reason, response.Error, got)
		})
	}
	// Non-API_ERROR refusals that carry any recognized cloud response (or an
	// untranslated prefix without Russian words) must also require a Russian
	// frame in RU, regardless of reason (D6).
	for _, tc := range []struct{ name, reason, lang, msg, want string }{
		{"not-found-bare-ca499-ru", clerrors.CodeNotFound, i18n.RU, "container-apps API 499: Instance type by resources not found", "missing Russian context"},
		{"not-found-bare-quote-ru", clerrors.CodeNotFound, i18n.RU, "«Instance type by resources not found»", "missing Russian context"},
		{"not-found-framed-ca499-ru", clerrors.CodeNotFound, i18n.RU, "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: «Instance type by resources not found»", ""},
		{"not-found-bare-ca499-en", clerrors.CodeNotFound, i18n.EN, "container-apps API 499: Instance type by resources not found", ""},
		{"not-found-short-en-prefix-ru", clerrors.CodeNotFound, i18n.RU, "Failed: HTTP 500: Request failed", "Failed"},
		{"usage-short-en-prefix-ru", clerrors.CodeUsage, i18n.RU, "Failed: HTTP 500: Request failed", "Failed"},
		{"compose-invalid-short-en-prefix-ru", clerrors.CodeComposeInvalid, i18n.RU, "Failed: HTTP 500: Request failed", "Failed"},
		{"not-found-product-prefix-ru", clerrors.CodeNotFound, i18n.RU, "Container Apps: HTTP 500: Request failed", "Container Apps"},
		{"usage-product-prefix-ru", clerrors.CodeUsage, i18n.RU, "Container Apps: HTTP 500: Request failed", "Container Apps"},
		{"compose-invalid-product-prefix-ru", clerrors.CodeComposeInvalid, i18n.RU, "Container Apps: HTTP 500: Request failed", "Container Apps"},
		{"not-found-product-and-en-ru", clerrors.CodeNotFound, i18n.RU, "Container Apps: Failed to open app: HTTP 500: Request failed", "Container Apps"},
		{"not-found-product-with-ru-frame", clerrors.CodeNotFound, i18n.RU, "Container Apps: Не удалось открыть приложение: HTTP 500: Request failed", ""},
		{"not-found-quoted-prefix", clerrors.CodeNotFound, i18n.RU, "Ошибка: «Request failed при чтении»: HTTP 500: provider response", "Request failed"},
		{"not-found-separate-quotes", clerrors.CodeNotFound, i18n.RU, "Сервис ответил: «Request failed при чтении»: HTTP 500: «provider response»", "Request failed"},
		{"not-found-quoted-http", clerrors.CodeNotFound, i18n.RU, "Ошибка: «при чтении: HTTP 500: Request failed»: HTTP 500: provider response", "Request failed"},
		{"not-found-quoted-http-russian", clerrors.CodeNotFound, i18n.RU, "Ошибка: «при чтении: HTTP 500: нет ответа»: HTTP 500: provider response", ""},
		{"not-found-http-body", clerrors.CodeNotFound, i18n.RU, "Ошибка: HTTP 500: Request failed", ""},
		{"usage-product-with-ru-frame-http-rejected", clerrors.CodeUsage, i18n.RU, "Container Apps: Не удалось открыть приложение: HTTP 500: Request failed", "Request failed"},
		{"compose-invalid-product-with-ru-frame-http-rejected", clerrors.CodeComposeInvalid, i18n.RU, "Container Apps: Не удалось открыть приложение: HTTP 500: Request failed", "Request failed"},
		{"usage-product-with-ru-frame", clerrors.CodeUsage, i18n.RU, "Container Apps: Не удалось открыть приложение", ""},
		{"compose-invalid-product-with-ru-frame", clerrors.CodeComposeInvalid, i18n.RU, "Container Apps: Не удалось открыть приложение", ""},
		{"usage-http-cyrillic-en", clerrors.CodeUsage, i18n.EN, "pass image or image_id, not both: HTTP 403: Повторите запрос", "cyrillic"},
		{"not-found-http-cyrillic-en", clerrors.CodeNotFound, i18n.EN, "image not found: HTTP 403: Повторите запрос", "cyrillic"},
		{"usage-lowercase-en-before-http-ru", clerrors.CodeUsage, i18n.RU, "укажите image или image_id, не оба: denied: HTTP 403: повторите запрос", "denied"},
		{"usage-lowercase-en-after-http-ru", clerrors.CodeUsage, i18n.RU, "укажите image или image_id, не оба: HTTP 403: denied", "denied"},
		{"usage-lowercase-en-standalone-ru", clerrors.CodeUsage, i18n.RU, "укажите image или image_id, не оба: denied", "denied"},
		{"usage-lowercase-en-before-iam-api-ru", clerrors.CodeUsage, i18n.RU, "denied: IAM API: укажите image или image_id, не оба", "denied"},
		{"usage-lowercase-en-before-ru", clerrors.CodeUsage, i18n.RU, "denied: укажите image или image_id, не оба", "denied"},
		{"usage-tool-prefix-before-ru", clerrors.CodeUsage, i18n.RU, "doctor: не прошли проверки: 1", ""},
		{"usage-flag-prefix-before-ru", clerrors.CodeUsage, i18n.RU, "--image-id: укажите image или image_id, не оба", ""},
		{"usage-snake-prefix-before-ru", clerrors.CodeUsage, i18n.RU, "image_id: укажите image или image_id, не оба", ""},
		{"usage-uuid-prefix-before-ru", clerrors.CodeUsage, i18n.RU, "00000000-0000-4000-8000-000000000001: укажите image или image_id, не оба", ""},
		{"api-error-iam-label-ru", clerrors.CodeAPIError, i18n.RU, "IAM API: Не удалось проверить ключ: HTTP 500: fixture", ""},
		{"api-error-iam-label-english-prefix-ru", clerrors.CodeAPIError, i18n.RU, "denied: IAM API: Не удалось проверить ключ: HTTP 500: fixture", "denied"},
		{"api-error-product-with-ru-frame", clerrors.CodeAPIError, i18n.RU, "Container Apps: Не удалось открыть приложение: HTTP 500: Request failed", ""},
		{"not-found-product-only-ru", clerrors.CodeNotFound, i18n.RU, "Container Apps", "missing Russian context"},
		{"not-found-ru-product-prefix-ru", clerrors.CodeNotFound, i18n.RU, "Каталог Container Apps: HTTP 500: Request failed", ""},
		{"not-found-empty-seg-after-ru", clerrors.CodeNotFound, i18n.RU, "Ошибка: : Request failed: HTTP 500: provider response", "Request failed"},
		{"not-found-leading-empty-seg", clerrors.CodeNotFound, i18n.RU, ": Request failed: HTTP 500: provider response", "Request failed"},
		{"not-found-only-empty-segs", clerrors.CodeNotFound, i18n.RU, ": : HTTP 500: provider response", "missing Russian context"},
		{"not-found-bare-reason-code", clerrors.CodeNotFound, i18n.RU, clerrors.CodeNotFound, "missing Russian context"},
		{"usage-bare-reason-code", clerrors.CodeUsage, i18n.RU, clerrors.CodeUsage, "missing Russian context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerLanguageIssue(tc.lang, tc.reason, "error", tc.msg, nil); got != tc.want {
				t.Errorf("D6 %s/%s %q: got %q, want %q", tc.lang, tc.reason, tc.msg, got, tc.want)
			}
		})
	}
}

func TestQA11_EchoedResourceName(t *testing.T) {
	const response = ": HTTP 500: Request failed"
	for _, tc := range []struct{ prefix, name, want string }{
		{"Container Apps: «Москва»", "Москва", "Container Apps"},
		{"Container Apps: Москва", "Москва", "Container Apps"},
		{"Container Apps: Не удалось открыть приложение", "Москва", ""},
		{"Ошибка: «Request failed при чтении»", "Request failed при чтении", ""},
		{"Ошибка: «Request failed при чтении»", "Другой ресурс", "Request failed"},
		{"Ошибка: «Blue: HTTP 500: app»: Request failed", "Blue: HTTP 500: app", "Request failed"},
		{"Ошибка: «Request failed при чтении»", "Request failed", "Request failed"},
	} {
		args := map[string]any{"name": tc.name}
		if got := answerLanguageIssue(i18n.RU, clerrors.CodeAPIError, "error", tc.prefix+response, args); got != tc.want {
			t.Errorf("prefix %q, name %q: got %q, want %q", tc.prefix, tc.name, got, tc.want)
		}
	}
	if issue := answerLanguageIssue(i18n.EN, clerrors.CodeAPIError, "error", `Cloud response: {"name":"Москва","error":"Нет ответа"}`, map[string]any{"name": "Москва"}); issue != "" {
		t.Errorf("echoed name in JSON response: %s", issue)
	}
}

// Each world runs a tool with a local failure and checks the resulting error,
// including tools that classify a service refusal as something besides API_ERROR.
func TestQA11_RefusalWorlds(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			check := func(t *testing.T, text string, failed bool, code string, callArgs map[string]any) {
				t.Helper()
				var r struct{ Reason, Error, Hint string }
				if err := json.Unmarshal([]byte(text), &r); err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatal(err)
				}
				if bad := nonStringAnswerLanguageFields(m); len(bad) > 0 {
					t.Fatalf("non-string language fields %v in tool response: %s", bad, text)
				}
				if !failed || r.Reason == "" || (code != "" && r.Reason != code) || r.Error == "" {
					t.Fatalf("unexpected tool response: %s", text)
				}
				if issue := apiLanguageIssue(lang, apiErrorPrefix(r.Error)); issue != "" {
					t.Errorf("%s error %q: %s", r.Reason, r.Error, issue)
				}
				for field, val := range answerLanguageFields(m) {
					if issue := answerLanguageIssue(lang, r.Reason, field, val, callArgs); issue != "" {
						t.Errorf("%s %s %q: %s", r.Reason, field, val, issue)
					}
					if field != "error" && !(lang == i18n.RU && isVerbatimCommandOrURL(val)) && (lang == i18n.RU) != hasCyrillic(val) {
						t.Errorf("%s %s in wrong language: %q", r.Reason, field, val)
					}
				}
			}
			t.Run("dns-service-body", func(t *testing.T) {
				rt := &contractRT{kind: "500text"}
				r := contractReg(t, rt)
				args := map[string]any{
					"zone_id": contractID, "name": "web", "record_type": "a", "value": "192.0.2.1", "type": "public",
				}
				_, text, failed := callNamed(t, r, "dns_record_create", args)
				if reqs := rt.take(); len(reqs) == 0 || contractWrites(reqs) != 0 || !strings.Contains(text, "dns API 500: Request failed") {
					t.Fatalf("expected the preflight read and its verbatim service response: %v, %s", reqs, text)
				}
				check(t, text, failed, clerrors.CodeAPIError, args)
			})
			t.Run("container-read-status", func(t *testing.T) {
				rt := &contractRT{kind: "500text"}
				r := contractReg(t, rt)
				args := map[string]any{"name": "web"}
				_, text, failed := callNamed(t, r, "ca_get", args)
				check(t, text, failed, clerrors.CodeAPIError, args)
				var result struct{ Error string }
				want := "container-apps API 500: Request failed"
				if lang == i18n.RU {
					want = "Сервис вернул ошибку: " + want
				}
				if err := json.Unmarshal([]byte(text), &result); err != nil || !strings.HasPrefix(result.Error, want) {
					t.Errorf("service error %q, want prefix %q", result.Error, want)
				}
			})
			t.Run("organization-empty-body", func(t *testing.T) {
				rt := &contractRT{kind: "500empty"}
				r := contractReg(t, rt)
				_, text, failed := callNamed(t, r, "org_projects", nil)
				if reqs := rt.take(); len(reqs) == 0 || contractWrites(reqs) != 0 || !strings.Contains(text, "Organization API: HTTP 500") {
					t.Fatalf("expected the organization's empty 500 on the project list: %v, %s", reqs, text)
				}
				check(t, text, failed, clerrors.CodeAPIError, nil)
			})
			t.Run("container-apps-499", func(t *testing.T) {
				rt := &contractRT{kind: "ca499"}
				r := contractReg(t, rt)
				args := map[string]any{"name": "web", "image": "example.invalid/app", "confirmed": true}
				_, text, failed := callNamed(t, r, "ca_deploy", args)
				if writes := contractWrites(rt.take()); writes != 1 || !strings.Contains(text, "499") || !strings.Contains(text, "Instance type by resources not found") {
					t.Fatalf("expected the quoted 499 from the create, writes=%d: %s", writes, text)
				}
				var r499 struct{ Reason string }
				if err := json.Unmarshal([]byte(text), &r499); err != nil || (r499.Reason != clerrors.CodeNotFound && r499.Reason != clerrors.CodeUsage) {
					t.Fatalf("unexpected 499 reason %q in %s", r499.Reason, text)
				}
				check(t, text, failed, "", args)
			})
			t.Run("vm-timeout", func(t *testing.T) {
				text, failed, _, _ := provisionRun(t, context.Background(), &progressCloud{states: []string{"creating"}}, false, output.ModeJSON, 20*time.Millisecond, nil)
				var r struct{ Status string }
				if err := json.Unmarshal([]byte(text), &r); err != nil || r.Status != "timeout" {
					t.Fatalf("expected VM timeout, got %s", text)
				}
				check(t, text, failed, clerrors.CodeVMProvisionFailed, map[string]any{"name": "web"})
			})
			t.Run("vm-timeout-cli-text", func(t *testing.T) {
				text, failed, seen, _ := provisionRun(t, context.Background(), &progressCloud{states: []string{"creating"}}, true, output.ModeText, 20*time.Millisecond, nil)
				var r struct{ Status string }
				if err := json.Unmarshal([]byte(text), &r); err != nil || r.Status != "timeout" {
					t.Fatalf("expected VM timeout, got %s", text)
				}
				check(t, text, failed, clerrors.CodeVMProvisionFailed, map[string]any{"name": "web"})
				if strings.TrimSpace(seen) == "" {
					t.Fatal("expected CLI progress and timeout hint output")
				}
				for _, line := range strings.Split(strings.TrimSpace(seen), "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					if issue := answerLanguageIssue(lang, clerrors.CodeVMProvisionFailed, "hint", line, map[string]any{"name": "web"}); issue != "" {
						t.Errorf("timeout progress/hint line %q: %s", line, issue)
					}
				}
			})
			t.Run("invalid-compose", func(t *testing.T) {
				for _, tc := range []struct {
					name, content string
				}{
					{"malformed-yaml", "services: ["},
					{"empty-services", "services: {}\n"},
				} {
					t.Run(tc.name, func(t *testing.T) {
						path := filepath.Join(t.TempDir(), "compose.yaml")
						if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
							t.Fatal(err)
						}
						rt := &contractRT{kind: "200"}
						r := contractRegCfg(t, rt, func(c *config.Config) { c.ComposeFile = path })
						args := map[string]any{"compose_file": path}
						_, text, failed := callNamed(t, r, "deploy", args)
						if reqs := rt.take(); len(reqs) != 0 {
							t.Fatalf("invalid compose must fail before any cloud call, got %v", reqs)
						}
						var res struct{ Hint string }
						if err := json.Unmarshal([]byte(text), &res); err != nil || res.Hint == "" {
							t.Fatalf("expected actionable compose hint, got %s", text)
						}
						check(t, text, failed, clerrors.CodeComposeInvalid, args)
					})
				}
			})
		})
	}
}

func TestQA11_ShortInstructionsAndVerbatimValues(t *testing.T) {
	for _, tc := range []struct {
		name, lang, text string
		reject           bool
	}{
		{"short-hint", i18n.RU, "Проверьте конфигурацию. Retry now.", true},
		{"single-word-english-hint", i18n.RU, "Retry!", true},
		{"bare-http-in-hint", i18n.RU, "HTTP 500: Request failed", true},
		{"different-error", i18n.RU, "Создание прервано: access denied", true},
		{"short-next", i18n.RU, "Reconnect later!", true},
		{"resource-name", i18n.RU, "Диск «Blue Rocket» уже существует.", false},
		{"product-name", i18n.RU, "Каталог Managed Kubernetes недоступен.", false},
		{"command", i18n.RU, "Запустите `evo vm list` и повторите.", false},
		{"machine-english", i18n.EN, "Retry now.", false},
		{"wrong-machine-hint", i18n.EN, "Retry now. Попробуйте снова.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if issue := answerLanguageIssue(tc.lang, "", "hint", tc.text, map[string]any{"name": "Blue Rocket"}); (issue != "") != tc.reject {
				t.Errorf("locale %s, issue %q for %q, want rejected=%t", tc.lang, issue, tc.text, tc.reject)
			}
		})
	}
}

func TestEnglishPhrase(t *testing.T) {
	for s, want := range map[string]bool{
		"provision: pass image or image_id, not both":       true,
		"1 — a zonal control plane, 3 — a regional one":     true,
		"Pass record_type as one of: A, AAAA, CNAME":        true,
		"Check the id: vpc_list shows the networks.":        true,
		"unknown argument(s) bogus":                         false, // "argument(s)" is not a word
		"Укажите image или image_id, не оба":                false,
		"Проверьте аргументы: 'evo tools describe vm_get'.": false,
		"VPC API 404: refused":                              false,
		"Запустите `evo s3 keys create` и повторите":        false,
	} {
		if got := englishPhrase(s) != ""; got != want {
			t.Errorf("englishPhrase(%q) = %q, want found=%v", s, englishPhrase(s), want)
		}
	}
}

// All twelve verbatim inputs of the external audit: eight plain examples
// and four service frames.
func TestQA11_OwnDiagnosticsInRussian(t *testing.T) {
	for _, text := range []string{
		"Не удалось выполнить запрос: Request failed",
		"Ошибка invalid state при проверке диска",
		"Не удалось: disk_id is invalid",
		"Повторы не помогли: failed after 3 retries",
		"Не удалось: can't open file",
		"Неверный ввод: non-empty value required",
		"Не удалось: 'cannot delete resource now'",
		"Не удалось: cannot delete resource now",
		"Ошибка Request failed: HTTP 500: body",
		"Ошибка can't load: HTTP 500: body",
		"Ошибка vm_id missing: HTTP 500: body",
		"Ошибка timeout: HTTP 500: body",
		"Сбой timeout: HTTP 500: body",
	} {
		t.Run(text, func(t *testing.T) {
			if englishPhrase(text) == "" {
				t.Errorf("missed untranslated words in %q", text)
			}
			if apiLanguageIssue(i18n.RU, apiErrorPrefix(text)) == "" {
				t.Errorf("missed untranslated frame in %q", text)
			}
		})
	}
}

// Status/reason and names are data; the partial's message, its explanation
// and next steps are all visible prose, even when reason is also present.
func TestQA11_AnswerLanguageFields(t *testing.T) {
	const userName = "cannot delete resource now"
	m := map[string]any{"reason": clerrors.CodeAPIError, "status": "partial", "resource_name": userName,
		"error":   "Не удалось получить запись: HTTP 500: cannot delete resource now",
		"message": "Сервис недоступен", "hint": "Проверьте запись", "cleanup_hint": "Повторите уборку",
		"note": "Имя ресурса: " + fmt.Sprintf("%q", userName), "next": "Выполните evo vpc fips", "warning": "Адрес тарифицируется"}
	args := map[string]any{"name": userName}
	fields := answerLanguageFields(m)
	for _, field := range []string{"error", "message", "hint", "cleanup_hint", "note", "next", "warning"} {
		good, ok := fields[field]
		if !ok || answerLanguageIssue(i18n.RU, clerrors.CodeAPIError, field, good, args) != "" {
			t.Errorf("lost valid Russian %s: %q", field, good)
		}
		if answerLanguageIssue(i18n.RU, clerrors.CodeAPIError, field, "Проверьте запись: 'please retry'", args) == "" {
			t.Errorf("%s: quoting evo's words hid its untranslated text", field)
		}
	}
	if _, ok := fields["resource_name"]; ok {
		t.Error("resource_name is data")
	}
	if issue := answerLanguageIssue(i18n.RU, clerrors.CodeUsage, "error", `protocol "bad value" — допустимо: tcp, udp, icmp`, map[string]any{"protocol": "bad value"}); issue != "" {
		t.Errorf("caller-supplied argument confused with prose: %s", issue)
	}
	if issue := answerLanguageIssue(i18n.EN, clerrors.CodeAPIError, "error", "Unable to read: HTTP 500: объект недоступен", nil); issue != "" {
		t.Errorf("rejected the service's own Russian quote on an English surface: %s", issue)
	}
	badHint := nonStringAnswerLanguageFields(map[string]any{
		"reason": clerrors.CodeAPIError,
		"error":  "Сервис вернул ошибку: dns API 500: Request failed",
		"hint":   []any{"Request failed"},
	})
	if _, ok := badHint["hint"]; !ok {
		t.Errorf("non-string array hint must be flagged, got %v", badHint)
	}
	for _, tc := range []struct {
		name string
		m    map[string]any
		want bool
	}{
		{"usage-empty-error", map[string]any{"reason": clerrors.CodeUsage, "status": "error", "error": ""}, true},
		{"status-error-without-reason-empty-error", map[string]any{"status": "error", "error": ""}, true},
		{"ok-status-empty-error", map[string]any{"status": "ok", "error": ""}, false},
	} {
		gotFields := answerLanguageFields(tc.m)
		v, ok := gotFields["error"]
		if ok != tc.want {
			t.Errorf("%s: answerLanguageFields error present=%v (val=%q), want %v", tc.name, ok, v, tc.want)
		}
		if tc.want {
			if issue := answerLanguageIssue(i18n.RU, clerrors.CodeUsage, "error", v, nil); issue != "missing Russian context" {
				t.Errorf("%s RU empty error: got %q, want %q", tc.name, issue, "missing Russian context")
			}
			if issue := answerLanguageIssue(i18n.EN, clerrors.CodeUsage, "error", v, nil); issue != "empty error" {
				t.Errorf("%s EN empty error: got %q, want %q", tc.name, issue, "empty error")
			}
		}
	}
	if issue := answerLanguageIssue(i18n.RU, clerrors.CodeUsage, "error", "type: значение не входит в список: public, private", map[string]any{"type": "bogus"}); issue != "" {
		t.Errorf("argument prefix before Cyrillic must be allowed, got %q", issue)
	}
	if issue := answerLanguageIssue(i18n.RU, clerrors.CodeUsage, "error", "denied: значение не входит в список: public, private", map[string]any{"type": "bogus"}); issue != "denied" {
		t.Errorf("untranslated lowercase prefix before Cyrillic must fail, got %q", issue)
	}
}

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

// langArgSets are the calls of the walk: empty, only what is required,
// everything, and everything with one argument missing or wrong.
func langArgSets(tl Tool) []map[string]any {
	full := contractArgs(tl)
	props := schemaProps(tl)
	for k, raw := range props {
		p, _ := raw.(map[string]any)
		if items, _ := p["items"].(map[string]any); p["type"] == "array" && items["type"] == "string" {
			full[k] = []any{"web.example.invalid"}
		}
	}
	with := func(base map[string]any, k string, v any) map[string]any {
		m := make(map[string]any, len(base)+1)
		for kk, vv := range base {
			m[kk] = vv
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	req := map[string]any{}
	for _, k := range schemaRequired(tl) {
		req[k] = full[k]
	}
	for _, set := range tl.Decl.RequiredOneOf {
		req[set[0]] = full[set[0]]
	}
	sets := []map[string]any{nil, {"confirmed": true}, {"bogus_arg": 1}, req, full,
		with(req, "confirmed", true), with(full, "confirmed", true)}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p, _ := props[k].(map[string]any)
		var bad []any
		switch p["type"] {
		case "integer", "number":
			bad = []any{float64(-1), float64(0), float64(1e6), "abc"}
		case "boolean":
			bad = []any{"yes", true}
		case "array":
			bad = []any{"a,b", []any{}, []any{"bad value!"}, []any{float64(0)}, float64(1)}
		case "object":
			bad = []any{"{", map[string]any{}, map[string]any{"bad key": float64(1)}}
		default:
			bad = []any{"", " ", "bad value!", "../x", "-1", "nope", strings.Repeat("a", 300),
				"00000000-0000-4000-8000-000000000002", "a.b", "10.0.0.0/33"}
		}
		sets = append(sets, with(full, k, nil))
		enum, _ := p["enum"].([]any)
		for _, e := range enum {
			sets = append(sets, with(full, k, e), with(req, k, e))
		}
		for _, v := range bad {
			sets = append(sets, with(full, k, v), with(req, k, v))
		}
	}
	return sets
}

type langCall struct {
	tool string
	args map[string]any
}

var answerLanguageFieldKeys = []string{"error", "message", "hint", "cleanup_hint", "note", "next", "warning", "resource_status_note"}

// These fields carry evo's words on failure, partial success and while a
// request is running. Status, reason, resource IDs and next_tool are data.
func answerLanguageFields(m map[string]any) map[string]string {
	fields := map[string]string{}
	if m["reason"] == nil && m["status"] == nil {
		return fields // Data-only answers have a separate CLI renderer and machine contract.
	}
	isErrorAnswer := m["reason"] != nil || m["status"] == "error"
	for _, key := range answerLanguageFieldKeys {
		if v, ok := m[key].(string); ok && (v != "" || (key == "error" && isErrorAnswer)) {
			fields[key] = v
		}
	}
	return fields
}

// nonStringAnswerLanguageFields reports any human-language field present with a
// non-nil, non-string value (such as hint: ["Request failed"]) so callers fail
// instead of silently skipping malformed fields.
func nonStringAnswerLanguageFields(m map[string]any) map[string]any {
	bad := map[string]any{}
	if m["reason"] == nil && m["status"] == nil {
		return bad
	}
	for _, key := range answerLanguageFieldKeys {
		if raw, exists := m[key]; exists && raw != nil {
			if _, ok := raw.(string); !ok {
				bad[key] = raw
			}
		}
	}
	return bad
}

func toolReasonAllowsCloudResponse(reason string) bool {
	switch reason {
	case clerrors.CodeUsage,
		clerrors.CodeConfigInvalid,
		clerrors.CodeComposeInvalid,
		clerrors.CodeComposeNotFound,
		clerrors.CodeConfirmationRequired,
		clerrors.CodeStateCorrupted,
		clerrors.CodeStateLocked,
		clerrors.CodeServerBusy,
		clerrors.CodeLoginTimeout,
		clerrors.CodeAuthRequired:
		return false
	default:
		return true
	}
}

func isLocalPrefixIdentifier(plain string, args map[string]any) bool {
	if _, ok := args[plain]; ok {
		return true
	}
	_, ok := cliSpecs[plain]
	return ok
}

func answerLanguageIssue(lang, reason, field, text string, args map[string]any) string {
	orig := text
	if strings.TrimSpace(orig) == "" {
		if lang == i18n.RU {
			return "missing Russian context"
		}
		return "empty " + field
	}
	// A quoted argument or an array of user-supplied names retains its
	// language. Never strip individual letters or spaces out of evo's words.
	for _, a := range args {
		if v, ok := a.(string); ok && strings.TrimSpace(v) != "" {
			if strings.ContainsAny(v, " ,") {
				text = blankEcho(text, "["+strings.ReplaceAll(v, ",", " ")+"]")
			}
			text = stripEchoedArgument(text, v)
		}
		if values := stringList(a); len(values) != 0 {
			text = blankEcho(text, "["+strings.Join(values, " ")+"]")
			for _, v := range values {
				text = stripEchoedArgument(text, v)
			}
		}
	}
	if field == "error" && (lang == i18n.RU || reason == clerrors.CodeAPIError) {
		allowCloud := toolReasonAllowsCloudResponse(reason)
		prefix, hasCloud := splitAPIErrorPrefix(orig, text, allowCloud)
		if reason == clerrors.CodeAPIError || (allowCloud && hasCloud) {
			return apiLanguageIssue(lang, prefix)
		}
		if !allowCloud && lang == i18n.RU {
			if cloudPrefix, hasCloudMarker := splitAPIErrorPrefix(orig, text, true); hasCloudMarker {
				if issue := apiLanguageIssue(lang, cloudPrefix); issue != "" {
					return issue
				}
			}
		}
		text = prefix
	}
	if lang == i18n.EN {
		if hasCyrillic(text) {
			return "cyrillic"
		}
		return ""
	}
	if field == "error" {
		if strings.TrimSpace(orig) != "" && !hasCyrillic(text) {
			return "missing Russian context"
		}
		if phrase := englishPhraseInCLIText(text); phrase != "" {
			return phrase
		}
		frameHasCyrillic := hasCyrillic(text)
		seenCyrillic := false
		for rest := text; rest != ""; {
			var seg string
			seg, rest, _ = cutErrorSegment(rest)
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			if hasCyrillic(seg) {
				seenCyrillic = true
				continue
			}
			if strings.Contains(seg, ",") || isVerbatimCommandOrURL(seg) {
				continue
			}
			if frameHasCyrillic && isAllowedProductSegment(seg) {
				continue
			}
			cleaned := commandOrURL().ReplaceAllString(apiProductName.ReplaceAllString(seg, " "), " ")
			for _, tok := range strings.Fields(cleaned) {
				w := strings.Trim(tok, "<([{«\"'`>,.;:!?)]}…»")
				plain := contractionMarks.Replace(w)
				if plainWord(plain) && (seenCyrillic || unicode.IsUpper(rune(plain[0])) || !isLocalPrefixIdentifier(plain, args)) {
					return seg
				}
			}
		}
		return ""
	}
	if field == "hint" || field == "cleanup_hint" || field == "next" || field == "note" || field == "warning" {
		if strings.TrimSpace(text) != "" && !hasCyrillic(text) {
			if isVerbatimCommandOrURL(text) {
				return ""
			}
			if phrase := englishPhraseInCLIText(text); phrase != "" {
				return phrase
			}
			return "missing Russian context"
		}
		return englishPhraseInCLIText(text)
	}
	return englishPhrase(text)
}

func blankEcho(text, echo string) string {
	return strings.ReplaceAll(text, echo, strings.Repeat(" ", len(echo)))
}

func stripEchoedArgument(text, value string) string {
	text = blankEcho(text, fmt.Sprintf("%q", value))
	text = blankEcho(text, "«"+value+"»")
	isSignedNum := len(value) >= 2 && value[0] == '-' && strings.IndexFunc(value[1:], func(r rune) bool { return r < '0' || r > '9' }) == -1
	isPath := strings.ContainsAny(value, `/\`) && !strings.Contains(value, "://")
	if strings.TrimSpace(value) != value || (!strings.Contains(value, " ") && !hasCyrillic(value) && !isSignedNum && !isPath) {
		return text
	}
	// Match a bare name only at word/token boundaries, so an argument that is a
	// substring of a Russian word or flag cannot erase the CLI's own context.
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
	tokenChar := func(r rune) bool { return word(r) || r == '-' || r == '/' || r == '\\' || r == '.' }
	for offset := 0; offset < len(text); {
		n := strings.Index(text[offset:], value)
		if n < 0 {
			break
		}
		if start, end := nextArgumentQuote(text[offset:]); start >= 0 && start <= n {
			offset += end
			continue
		}
		start := offset + n
		end := start + len(value)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		blocked := word(before) || word(after)
		if isSignedNum || isPath {
			blocked = (start > 0 && tokenChar(before)) || (end < len(text) && tokenChar(after))
		}
		if !blocked {
			text = text[:start] + strings.Repeat(" ", len(value)) + text[end:]
		}
		offset = end
	}
	return text
}

// walkLang calls every tool with every set of langArgSets and returns the
// complaints: in ru an English phrase, in en Cyrillic, in the message or
// the hint of a local refusal.
func walkLang(t *testing.T, lang, kind string, edit func(*config.Config)) (bad map[string]string, n int, left map[string]bool) {
	i18n.SetLang(lang)
	bad = map[string]string{}
	left = map[string]bool{}
	var mu sync.Mutex
	n = walkAnswersStatus(t, kind, edit, func(c langCall, m map[string]any, isErr bool) {
		reason, _ := m["reason"].(string)
		if reason == "" {
			reason = fmt.Sprint("status ", m["status"])
		}
		recordIssue := func(field, rsn, s, what string) {
			if what == "" {
				return
			}
			if strings.HasPrefix(rsn, "status ") && successEnglishLeft[c.tool+" "+field] != "" {
				mu.Lock()
				left[c.tool+" "+field] = true
				mu.Unlock()
				return
			}
			if rsn == clerrors.CodeAPIError && field == "error" && apiErrorEnglishLeft[c.tool] {
				mu.Lock()
				left[c.tool] = true
				mu.Unlock()
				return
			}
			key := fmt.Sprintf("%s %s %s: %s", c.tool, rsn, field, s)
			mu.Lock()
			if _, ok := bad[key]; !ok {
				b, _ := json.Marshal(c.args)
				bad[key] = fmt.Sprintf("[%s] args=%.200s", what, b)
			}
			mu.Unlock()
		}
		for field, raw := range nonStringAnswerLanguageFields(m) {
			recordIssue(field, reason, fmt.Sprint(raw), fmt.Sprintf("non-string %T", raw))
		}
		fields := answerLanguageFields(m)
		if isErr {
			if v, ok := m["error"].(string); ok {
				fields["error"] = v
			}
		}
		for field, s := range fields {
			recordIssue(field, reason, s, answerLanguageIssue(lang, reason, field, s, c.args))
		}
		if refusals, ok := m["refusals"].([]any); ok {
			for _, raw := range refusals {
				rm, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				rr, _ := rm["reason"].(string)
				for _, rf := range []string{"error", "hint"} {
					if rv, exists := rm[rf]; exists && rv != nil {
						if rs, ok := rv.(string); ok {
							if rs != "" || rf == "error" {
								recordIssue("refusals."+rf, rr, rs, answerLanguageIssue(lang, rr, rf, rs, c.args))
							}
						} else {
							recordIssue("refusals."+rf, rr, fmt.Sprint(rv), fmt.Sprintf("non-string %T", rv))
						}
					}
				}
			}
		}
	})
	return bad, n, left
}

// walkAnswers calls every tool of a registry whose cloud answers every
// request as kind (contractRT), its configuration edited by edit, with each
// of its langArgSets, and hands each JSON object answer to check (called
// from several goroutines). It returns the number of calls.
func walkAnswers(t *testing.T, kind string, edit func(*config.Config), check func(c langCall, m map[string]any)) int {
	return walkAnswersStatus(t, kind, edit, func(c langCall, m map[string]any, _ bool) {
		check(c, m)
	})
}

func walkAnswersStatus(t *testing.T, kind string, edit func(*config.Config), check func(c langCall, m map[string]any, isErr bool)) int {
	rt := &contractRT{kind: kind}
	reg := contractRegCfg(t, rt, edit)
	var calls []langCall
	for _, tl := range reg.Tools() {
		for _, a := range langArgSets(tl) {
			calls = append(calls, langCall{tl.Name, a})
		}
	}
	ch := make(chan langCall)
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range ch {
				tl, _ := reg.Lookup(c.tool)
				text, isErr, pan := contractCall(tl, c.args, 150*time.Millisecond)
				if pan != "" {
					continue
				}
				var m map[string]any
				if json.Unmarshal([]byte(text), &m) != nil {
					continue
				}
				check(c, m, isErr)
			}
		}()
	}
	for _, c := range calls {
		ch <- c
	}
	close(ch)
	wg.Wait()
	return len(calls)
}

func TestQA11_ToolErrorsSpeakCLILanguage(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	stillEnglish := map[string]bool{}
	defer func() {
		for tool := range apiErrorEnglishLeft {
			if !stillEnglish[tool] {
				t.Errorf("apiErrorEnglishLeft names %s, whose API_ERROR speaks Russian: remove the line", tool)
			}
		}
		for key := range successEnglishLeft {
			if !stillEnglish[key] {
				t.Errorf("successEnglishLeft names %q, which speaks Russian now: remove the line", key)
			}
		}
	}()
	// No S3 keys, no image, no project: the CONFIG_INVALID answers.
	bare := func(c *config.Config) { c.S3 = config.S3Config{}; c.ImageID = ""; c.ProjectID = "" }
	for _, lang := range []string{i18n.RU, i18n.EN} {
		for _, run := range []struct {
			kind string
			edit func(*config.Config)
		}{{"500", nil}, {"404", nil}, {"200", nil}, {"500", bare}} {
			kind := run.kind
			if run.edit != nil {
				kind += "-bare"
			}
			bad, n, left := walkLang(t, lang, run.kind, run.edit)
			for tool := range left {
				stillEnglish[tool] = true
			}
			if n < 3000 {
				t.Fatalf("only %d calls", n)
			}
			keys := make([]string, 0, len(bad))
			for k := range bad {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				t.Errorf("%s/%s %s %s", lang, kind, k, bad[k])
			}
		}
	}
}

// QA-11, the same round: vm_get with vm_id and name, image_get with image
// and image_id took one of them silently. Both are USAGE before the cloud,
// as release_floating_ip with id and ip_address (QA-8).
func TestQA11_BothArgumentsOfAPair(t *testing.T) {
	runUsageCases(t, []usageCase{
		{"vm_get", map[string]any{"vm_id": qaID1, "name": "web"}, "pass vm_id or name, not both"},
		{"vm_get", map[string]any{"vm_id": qaID1, "name": qaID1}, "not both"},
		{"image_get", map[string]any{"image": "Ubuntu-24.04", "image_id": qaID1}, "pass image or image_id, not both"},
	})
}
