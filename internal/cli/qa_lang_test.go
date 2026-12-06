// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// QA-11 (QA 20.10): при русском языке CLI message ошибки инструмента был
// английским при русском hint: `evo vm create web --image U --image-id
// <uuid>` — «provision: pass image or image_id, not both» и «Проверьте
// аргументы». Сообщения и подсказки — на языке CLI (docs/exit-codes.md); с
// EVO_LANG=en — без кириллицы. Обход всех инструментов —
// TestQA11_ToolErrorsSpeakCLILanguage в internal/tools.

const qaLangUUID = "00000000-0000-4000-8000-000000000001"

func hasCyrillicText(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

var (
	cliContractionMarks = strings.NewReplacer("'", "", "’", "")
	cliCloudSegment     = regexp.MustCompile(`^(?:[\w.-]+ API \d{3}|HTTP \d{3})$`)
	cliServiceLabel     = regexp.MustCompile(`^(?:Organization|[A-Z][A-Z0-9._-]+|[a-z][a-z0-9._-]*) API$`)
	cliTransportStatus  = regexp.MustCompile(`^API (?:returned status \d{3}(?: after \d+ retries)?|вернул статус \d{3}(?: после \d+ повторов)?)$`)
	cliProductName      = regexp.MustCompile(`\b(?:Managed Kubernetes|Container Apps?|Kafka|Redis|Certificate Manager|Let's Encrypt|Object Storage|Evolution DNS)\b`)
	cliArgToken         = regexp.MustCompile(`^(?:--?[A-Za-z0-9][A-Za-z0-9_-]*(?:=\S+)?|<[A-Za-z0-9_|.-]+>|[A-Za-z0-9][A-Za-z0-9._:,/=-]*)$`)
	cliQuoteStart       = regexp.MustCompile(`«|"(?:[^"\\]|\\.)*"`)
	cliRequestIDSuffix  = regexp.MustCompile(`\s+\((?:X-Request-Id|request_id|trace_id)[: ]\s*[A-Za-z0-9._:-]+\)$`)
)

var cliRoot = sync.OnceValue(func() *cobra.Command {
	root := newRootCmd()
	root.InitDefaultHelpCmd()
	return root
})

var cliKnownCommands = sync.OnceValue(func() []string {
	seen := map[string]bool{}
	var commands []string
	add := func(cmd string) {
		cmd = strings.TrimSpace(cmd)
		if cmd != "" && !seen[cmd] {
			seen[cmd] = true
			commands = append(commands, cmd)
		}
	}
	for _, cmd := range []string{"helm install", "kubectl get pods -A", "get pods -A", "docker compose up", "compose up", "docker login", "evo s3 keys create"} {
		add(cmd)
	}
	var walk func(prefix string, c *cobra.Command)
	walk = func(prefix string, c *cobra.Command) {
		for _, sub := range c.Commands() {
			names := append([]string{sub.Name()}, sub.Aliases...)
			for _, name := range names {
				path := prefix + " " + name
				add(path)
				walk(path, sub)
			}
		}
	}
	walk("evo", cliRoot())
	sort.Slice(commands, func(i, j int) bool { return len(commands[i]) > len(commands[j]) })
	escaped := make([]string, 0, len(commands))
	for _, cmd := range commands {
		escaped = append(escaped, regexp.QuoteMeta(cmd))
	}
	return escaped
})

var cliCommandOrURL = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`https?://\S+|\b(?:` + strings.Join(cliKnownCommands(), "|") + `)\b`)
})

func cliPlainWord(w string) bool {
	if w == "" {
		return false
	}
	for i, r := range w {
		if r > unicode.MaxASCII || !unicode.IsLetter(r) {
			return false
		}
		if i > 0 && unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

func validCLIFlagValue(fl *pflag.Flag, val string) bool {
	if val == "" || !cliArgToken.MatchString(val) {
		return false
	}
	switch fl.Value.Type() {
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

func lookupCLIFlag(cmd *cobra.Command, name string, isLong bool) *pflag.Flag {
	if name == "" {
		return nil
	}
	sets := []*pflag.FlagSet{cmd.InheritedFlags(), cmd.PersistentFlags(), cmd.LocalFlags(), cmd.Flags()}
	for _, set := range sets {
		if set == nil {
			continue
		}
		if isLong {
			if f := set.Lookup(name); f != nil {
				return f
			}
		} else if len(name) == 1 {
			if f := set.ShorthandLookup(name); f != nil {
				return f
			}
		}
	}
	return nil
}

func isInheritedCLIFlag(cmd *cobra.Command, name string, isLong bool) bool {
	set := cmd.InheritedFlags()
	if set == nil || name == "" {
		return false
	}
	if isLong {
		return set.Lookup(name) != nil
	}
	return len(name) == 1 && set.ShorthandLookup(name) != nil
}

func isCLIFlagToken(s string) bool {
	return len(s) >= 2 && s[0] == '-' && s != "--"
}

func tokenizeCLIShell(s string) ([]string, bool) {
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

func isValidCLIEvoCommand(s string) bool {
	if strings.ContainsAny(s, ";|&\r\n") {
		return false
	}
	toks, ok := tokenizeCLIShell(s)
	if !ok || len(toks) < 2 || toks[0] != "evo" {
		return false
	}
	root := cliRoot()
	cmd := root
	var pos []string
	type usedFlag struct {
		name   string
		isLong bool
	}
	var usedFlags []usedFlag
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
		if !restMode && isCLIFlagToken(a) {
			if strings.HasPrefix(a, "---") {
				return false
			}
			isLong := strings.HasPrefix(a, "--")
			name, hasVal, _ := splitFlag(a)
			if name == "" || (!isLong && len(name) != 1) {
				return false
			}
			if (isLong && name == "help") || (!isLong && name == "h") {
				helpVal := true
				if hasVal {
					_, val, _ := strings.Cut(a, "=")
					var err error
					helpVal, err = strconv.ParseBool(val)
					if err != nil {
						return false
					}
				}
				sawHelp = helpVal
				continue
			}
			fl := lookupCLIFlag(cmd, name, isLong)
			if fl == nil {
				return false
			}
			usedFlags = append(usedFlags, usedFlag{name: name, isLong: isLong})
			if hasVal {
				_, val, _ := strings.Cut(a, "=")
				if !validCLIFlagValue(fl, val) {
					return false
				}
				continue
			}
			if flagNeedsValue(fl) {
				if i+1 >= len(argv) || !validCLIFlagValue(fl, argv[i+1]) {
					return false
				}
				i++
			}
			continue
		}
		if !restMode && len(pos) == 0 {
			if sub := findSub(cmd, a); sub != nil {
				// Any flag passed before a subcommand must be inherited by that
				// subcommand; local flags of an ancestor (such as root --version)
				// are rejected by Cobra on subcommands.
				for _, uf := range usedFlags {
					if !isInheritedCLIFlag(sub, uf.name, uf.isLong) {
						return false
					}
				}
				cmd = sub
				continue
			}
		}
		if !cliArgToken.MatchString(a) {
			return false
		}
		pos = append(pos, a)
		if strings.Contains(cmd.Use, "...") {
			restMode = true
		}
	}
	if cmd == root {
		return false
	}
	for _, uf := range usedFlags {
		if lookupCLIFlag(cmd, uf.name, uf.isLong) == nil {
			return false
		}
	}
	if sawHelp {
		return len(pos) == 0 || checkArity(cmd, pos, false) == nil
	}
	if !cmd.Runnable() {
		return false
	}
	return checkArity(cmd, pos, true) == nil
}

type cliTokenSpan struct {
	text  string
	start int
	end   int
}

func scanEmbeddedEvoSpan(s string, start int) []cliTokenSpan {
	var closeDelim byte
	if start > 0 {
		switch s[start-1] {
		case '`', '\'', '"':
			closeDelim = s[start-1]
		case '(':
			closeDelim = ')'
		}
	}
	var toks []cliTokenSpan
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
		if raw == "" || hasCyrillicText(raw) || raw == "—" || raw == "–" {
			break
		}
		trimmed := strings.TrimRight(raw, ".,;:!?)»—–")
		if closeDelim != 0 {
			trimmed = strings.TrimRight(trimmed, string(closeDelim))
		}
		if trimmed == "" {
			break
		}
		toks = append(toks, cliTokenSpan{text: trimmed, start: tokStart, end: tokStart + len(trimmed)})
		if len(trimmed) < len(raw) {
			break
		}
	}
	return toks
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := s[idx-1]
	return !((prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' || prev == '-' || prev == '/' || prev == '.')
}

func isCLIPathPrefix(toks []cliTokenSpan) bool {
	if len(toks) < 2 || toks[0].text != "evo" {
		return false
	}
	return findSub(cliRoot(), toks[1].text) != nil
}

func isBareCLICommandPath(toks []cliTokenSpan) bool {
	if len(toks) < 2 || toks[0].text != "evo" {
		return false
	}
	if len(toks) == 4 && toks[1].text == "s3" && toks[2].text == "keys" && toks[3].text == "create" {
		return true
	}
	cmd := cliRoot()
	for _, tk := range toks[1:] {
		sub := findSub(cmd, tk.text)
		if sub == nil {
			return false
		}
		cmd = sub
	}
	return true
}

// stripEmbeddedCLIEvoCommands validates embedded `evo ...` command invocations
// inside Russian prose using the same Cobra command/flag/arity rules as
// standalone hints. Valid invocations (or bare command paths without arguments)
// are replaced with " · "; invalid invocations are rejected as a whole without
// truncating to a valid prefix.
func stripEmbeddedCLIEvoCommands(s string) (string, string) {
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
		if !isWordBoundaryBefore(s, idx) || afterEvo >= len(s) || (s[afterEvo] != ' ' && s[afterEvo] != '\t') {
			out.WriteString(s[pos:afterEvo])
			pos = afterEvo
			continue
		}
		toks := scanEmbeddedEvoSpan(s, idx)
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
		if isValidCLIEvoCommand(fullCmd) || isBareCLICommandPath(toks) ||
			(len(toks) == 2 && (toks[1].text == "--help" || toks[1].text == "-h" || toks[1].text == "--version")) {
			out.WriteString(s[pos:idx])
			out.WriteString(" · ")
			pos = toks[len(toks)-1].end
			continue
		}
		if isCLIFlagToken(toks[1].text) || isCLIPathPrefix(toks) {
			return "", s[toks[0].start:toks[len(toks)-1].end]
		}
		out.WriteString(s[pos:afterEvo])
		pos = afterEvo
	}
	return out.String(), ""
}

func isValidCLIHTTPURL(s string) bool {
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

func isCLIVerbatimCommandOrURL(s string) bool {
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
		return isValidCLIHTTPURL(trimmed)
	}
	switch trimmed {
	case "helm install", "kubectl get pods -A", "get pods -A", "docker compose up", "compose up", "docker login":
		return true
	}
	if strings.HasPrefix(trimmed, "evo ") {
		return isValidCLIEvoCommand(trimmed)
	}
	return false
}

func isCLIAllowedProductSegment(seg string) bool {
	stripped := cliProductName.ReplaceAllString(seg, "")
	for _, r := range stripped {
		if !unicode.IsPunct(r) && !unicode.IsSpace(r) {
			return false
		}
	}
	return stripped != seg
}

func cliGuillemetQuoteLen(msg string) int {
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

func isCLICloudQuote(s string) bool {
	return s != "" && cliGuillemetQuoteLen(s) == len(s)
}

func nextCLIQuote(s string) (int, int) {
	for offset := 0; offset < len(s); {
		match := cliQuoteStart.FindStringIndex(s[offset:])
		if match == nil {
			break
		}
		start, end := offset+match[0], offset+match[1]
		if s[start] == '"' {
			return start, end
		}
		if n := cliGuillemetQuoteLen(s[start:]); n > 0 {
			return start, start + n
		}
		offset = end
	}
	return -1, -1
}

func cutCLIErrorSegment(s string) (string, string, bool) {
	for offset := 0; ; {
		before, rest, more := strings.Cut(s[offset:], ": ")
		if !more {
			return s, "", false
		}
		start, end := nextCLIQuote(s[offset:])
		if start < 0 || start > len(before) {
			return s[:offset+len(before)], rest, true
		}
		offset += end
	}
}

func splitCLIErrorPrefix(msg, visible string) (string, bool) {
	trimmed := cliRequestIDSuffix.ReplaceAllString(msg, "")
	hasCloud := trimmed != msg
	msg = trimmed
	visible = visible[:len(trimmed)]
	var own []string
	for {
		seg, rest, more := cutCLIErrorSegment(visible)
		seg = strings.TrimSpace(seg)
		quotedBody := len(own) == 0 && isCLICloudQuote(msg)
		rawJSON := (strings.HasPrefix(msg, "{") || strings.HasPrefix(msg, "[")) && json.Valid([]byte(msg))
		libraryError := msg == io.EOF.Error() || msg == context.DeadlineExceeded.Error() || msg == context.Canceled.Error()
		if cliCloudSegment.MatchString(seg) || rawJSON || quotedBody || libraryError {
			hasCloud = true
			break
		}
		if cliServiceLabel.MatchString(seg) {
			hasCloud = true
		} else if !clerrors.IsCode(seg) {
			own = append(own, seg)
		}
		originalRest := msg[len(visible)-len(rest):]
		if strings.HasSuffix(seg, "Ответ облака") || seg == "Сервис ответил" || strings.HasSuffix(seg, "Cloud response") {
			hasCloud = true
			if isCLICloudQuote(originalRest) {
				break
			}
		}
		if cliTransportStatus.MatchString(seg) {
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

func cliEnglishPhrase(s string) string {
	s = cliProductName.ReplaceAllString(s, " · ")
	var invalidCmd string
	s, invalidCmd = stripEmbeddedCLIEvoCommands(s)
	if invalidCmd != "" {
		return invalidCmd
	}
	s = cliCommandOrURL().ReplaceAllString(s, " · ")
	var run []string
	for _, tok := range strings.Fields(s) {
		core := strings.TrimLeft(tok, "<([{«\"'`")
		if core != tok {
			run = nil
		}
		trimmed := strings.TrimRight(core, ">,.;:!?)]}…»\"'`")
		if cliPlainWord(cliContractionMarks.Replace(trimmed)) {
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
		for _, heading := range []string{"Ошибка ", "Сбой "} {
			if rest, ok := strings.CutPrefix(seg, heading); ok && !hasCyrillicText(rest) {
				for _, word := range strings.Fields(rest) {
					if cliPlainWord(word) {
						return word
					}
				}
			}
		}
	}
	return ""
}

var cliSingleWordCommands = sync.OnceValue(func() map[string]bool {
	cmds := map[string]bool{"evo": true}
	for _, sub := range cliRoot().Commands() {
		if cliPlainWord(sub.Name()) && !unicode.IsUpper(rune(sub.Name()[0])) {
			cmds[sub.Name()] = true
		}
	}
	return cmds
})

func isCLILocalPrefixIdentifier(plain string, argNames map[string]bool) bool {
	if argNames[plain] {
		return true
	}
	return cliSingleWordCommands()[plain]
}

func cliCallArgNames(argv []string) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "call" && i > 0 && argv[i-1] == "tools" && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
			names[argv[i+1]] = true
		}
		if a == "--arg" && i+1 < len(argv) {
			if k, _, ok := strings.Cut(argv[i+1], "="); ok && k != "" {
				names[k] = true
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--arg="); ok {
			if k, _, ok := strings.Cut(rest, "="); ok && k != "" {
				names[k] = true
			}
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--"); ok && rest != "" {
			k, _, _ := strings.Cut(rest, "=")
			if k != "" {
				names[k] = true
			}
		}
	}
	return names
}

func cliLatinSegment(prefix string, strictAllSegments bool, argNames map[string]bool) string {
	if strings.TrimSpace(prefix) == "" {
		return ""
	}
	frameHasCyrillic := hasCyrillicText(prefix)
	seenCyrillic := false
	for rest := prefix; rest != ""; {
		var seg string
		seg, rest, _ = cutCLIErrorSegment(rest)
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if !hasCyrillicText(seg) {
			if frameHasCyrillic && isCLIAllowedProductSegment(seg) {
				continue
			}
			if isCLIVerbatimCommandOrURL(seg) {
				continue
			}
			if strictAllSegments {
				if !seenCyrillic && frameHasCyrillic && argNames[seg] {
					continue
				}
				return seg
			}
			if phrase := cliEnglishPhrase(seg); phrase != "" {
				return phrase
			}
			if !strings.Contains(seg, ",") {
				cleaned := cliCommandOrURL().ReplaceAllString(cliProductName.ReplaceAllString(seg, " "), " ")
				for _, tok := range strings.Fields(cleaned) {
					w := strings.Trim(tok, "<([{«\"'`>,.;:!?)]}…»")
					plain := cliContractionMarks.Replace(w)
					if cliPlainWord(plain) && (seenCyrillic || unicode.IsUpper(rune(plain[0])) || !isCLILocalPrefixIdentifier(plain, argNames)) {
						return seg
					}
				}
			}
			continue
		}
		seenCyrillic = true
		if phrase := cliEnglishPhrase(seg); phrase != "" {
			return phrase
		}
	}
	return ""
}

func cliBlankEchoes(s string, echoed []string) string {
	for _, v := range echoed {
		if strings.TrimSpace(v) == "" {
			continue
		}
		for _, form := range []string{fmt.Sprintf("%q", v), "«" + v + "»", "'" + v + "'"} {
			s = strings.ReplaceAll(s, form, strings.Repeat(" ", len(form)))
		}
		// Only blank unquoted values when they are filesystem paths or contain
		// spaces/Cyrillic; never erase bare CLI subcommand/argument words such
		// as "call" or "tools" out of evo's own prose.
		if strings.ContainsAny(v, `/\ `) || hasCyrillicText(v) {
			s = strings.ReplaceAll(s, v, strings.Repeat(" ", len(v)))
		}
	}
	return s
}

func cliReasonAllowsCloudResponse(reason string) bool {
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

func cliLanguageIssue(lang, reason, field, text string, echoed []string) string {
	return cliLanguageIssueWithArgs(lang, reason, field, text, echoed, nil)
}

func cliLanguageIssueWithArgs(lang, reason, field, text string, echoed []string, argNames map[string]bool) string {
	orig := text
	if strings.TrimSpace(orig) == "" {
		if lang == i18n.RU {
			return "missing Russian context"
		}
		return "empty " + field
	}
	visible := cliBlankEchoes(text, echoed)
	if lang == i18n.EN {
		if hasCyrillicText(visible) {
			return "cyrillic"
		}
		return ""
	}
	if field == "error" {
		if cliReasonAllowsCloudResponse(reason) {
			prefix, hasCloud := splitCLIErrorPrefix(orig, visible)
			strict := reason == clerrors.CodeAPIError || hasCloud
			if !hasCyrillicText(prefix) {
				if seg := cliLatinSegment(prefix, strict, argNames); seg != "" {
					return seg
				}
				return "missing Russian context"
			}
			return cliLatinSegment(prefix, strict, argNames)
		}
		if cloudPrefix, hasCloudMarker := splitCLIErrorPrefix(orig, visible); hasCloudMarker {
			if !hasCyrillicText(cloudPrefix) {
				if seg := cliLatinSegment(cloudPrefix, true, argNames); seg != "" {
					return seg
				}
				return "missing Russian context"
			}
			if seg := cliLatinSegment(cloudPrefix, true, argNames); seg != "" {
				return seg
			}
		}
		if !hasCyrillicText(visible) {
			if seg := cliLatinSegment(visible, false, argNames); seg != "" {
				return seg
			}
			return "missing Russian context"
		}
		return cliLatinSegment(visible, false, argNames)
	}
	if strings.TrimSpace(visible) != "" && !hasCyrillicText(visible) && !isCLIVerbatimCommandOrURL(visible) {
		if phrase := cliEnglishPhrase(visible); phrase != "" {
			return phrase
		}
		return "missing Russian context"
	}
	return cliLatinSegment(visible, false, argNames)
}

func TestQA11_ToolErrorsInCLILanguage(t *testing.T) {
	cases := []struct {
		args   []string
		reason string
		ru, en string // a piece of the message in each language
	}{
		{[]string{"vm", "create", "web", "--image", "Ubuntu-24.04", "--image-id", qaLangUUID},
			clerrors.CodeUsage, "не оба", "not both"},
		{[]string{"k8s", "create", "--name", "web", "--master-count", "2"},
			clerrors.CodeUsage, "master_count должен быть 1, 3 или 5", "master_count must be 1, 3 or 5"},
		{[]string{"tools", "call", "dns_zone_create", "--arg", "domain=example.com.", "--arg", "type=bogus"},
			clerrors.CodeUsage, "не входит в список", "is not one of"},
		{[]string{"s3", "buckets"},
			clerrors.CodeConfigInvalid, "не заданы ключи S3", "S3 credentials not configured"},
		// QA-11, the same round: both arguments of a pair were one taken
		// silently.
		{[]string{"tools", "call", "vm_get", "--arg", "vm_id=" + qaLangUUID, "--arg", "name=web"},
			clerrors.CodeUsage, "укажите vm_id или name, не оба", "pass vm_id or name, not both"},
		{[]string{"tools", "call", "image_get", "--arg", "image_id=" + qaLangUUID, "--arg", "image=Ubuntu-24.04"},
			clerrors.CodeUsage, "укажите image или image_id, не оба", "pass image or image_id, not both"},
	}
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			old := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(old) })
			fc := setupCLI(t)
			for _, c := range cases {
				// Russian: the person's text, without --json
				// (personError); --json is English in both (D6).
				code, _, stderr := runCLI(t, "", append([]string{"--json"}, c.args...)...)
				e := lastJSONError(t, stderr)
				jsonHint := e.Hint
				if lang == i18n.RU {
					code, e = personError(t, c.args...)
				}
				want := c.ru
				if lang == i18n.EN {
					want = c.en
				}
				if e.Reason != c.reason || code != clerrors.ExitCode(clerrors.New(c.reason, "", "")) || !strings.Contains(e.Message, want) {
					t.Errorf("%v: exit %d, %+v; want %s and %q in the message", c.args, code, e, c.reason, want)
				}
				argNames := cliCallArgNames(c.args)
				if issue := cliLanguageIssueWithArgs(lang, e.Reason, "error", e.Message, nil, argNames); issue != "" {
					t.Errorf("%v (%s) message %q: %s", c.args, lang, e.Message, issue)
				}
				if e.Hint != "" || jsonHint != "" {
					if issue := cliLanguageIssueWithArgs(lang, e.Reason, "hint", e.Hint, nil, argNames); issue != "" {
						t.Errorf("%v (%s) hint %q: %s", c.args, lang, e.Hint, issue)
					}
				}
			}
			if n := fc.iamCalls.Load(); n != 0 {
				t.Errorf("IAM asked %d times", n)
			}
		})
	}
}

type ca499RT struct{}

func (ca499RT) RoundTrip(r *http.Request) (*http.Response, error) {
	hdr := http.Header{"Content-Type": {"application/json"}, "Retry-After": {"0"}}
	code, body := http.StatusOK, `{"items":[],"total":0}`
	switch {
	case strings.HasSuffix(r.URL.Path, "/iam/token"):
		body = `{"access_token":"tok","expires_in":3600}`
	case r.Method == http.MethodPost:
		code = 499
		body = `{"message":"Instance type by resources not found"}`
	}
	return &http.Response{StatusCode: code, Header: hdr, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestQA11_ComposeAndCloud499InCLILanguage(t *testing.T) {
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			old := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(old) })

			setupCLI(t)
			t.Setenv("CLOUDRU_KEY_ID", "test-key")
			t.Setenv("CLOUDRU_SECRET", "test-secret")
			t.Setenv("CLOUDRU_PROJECT_ID", qaLangUUID)

			oldRT := httpretry.DefaultBase
			httpretry.DefaultBase = ca499RT{}
			t.Cleanup(func() { httpretry.DefaultBase = oldRT })

			composePath := filepath.Join(t.TempDir(), "compose.yaml")
			if err := os.WriteFile(composePath, []byte("services: ["), 0o600); err != nil {
				t.Fatal(err)
			}
			_, jsonOut, jsonErr := runCLI(t, "", "--json", "deploy", "-f", composePath)
			je := lastJSONError(t, jsonErr)
			if hasCyrillicText(jsonOut) || hasCyrillicText(je.Message) || hasCyrillicText(je.Hint) {
				t.Errorf("--json must stay English in %s: %+v", lang, je)
			}
			code, pe := personError(t, "deploy", "-f", composePath)
			if pe.Reason != clerrors.CodeComposeInvalid || code != clerrors.ExitCode(clerrors.New(clerrors.CodeComposeInvalid, "", "")) {
				t.Errorf("deploy broken compose: exit %d, %+v", code, pe)
			}
			if issue := cliLanguageIssue(lang, pe.Reason, "error", pe.Message, []string{composePath}); issue != "" {
				t.Errorf("deploy broken compose (%s) message %q: %s", lang, pe.Message, issue)
			}
			if pe.Hint == "" {
				t.Errorf("deploy broken compose (%s): expected hint, got %+v", lang, pe)
			} else if issue := cliLanguageIssue(lang, pe.Reason, "hint", pe.Hint, []string{composePath}); issue != "" {
				t.Errorf("deploy broken compose (%s) hint %q: %s", lang, pe.Hint, issue)
			}

			_, _, jsonErr499 := runCLI(t, "", "--json", "ca", "deploy", "web", "--image", "example.invalid/app", "--yes")
			je499 := lastJSONError(t, jsonErr499)
			if hasCyrillicText(je499.Message) || hasCyrillicText(je499.Hint) || !strings.Contains(je499.Message, "Instance type by resources not found") {
				t.Errorf("ca deploy 499 --json (%s): %+v", lang, je499)
			}
			_, pe499 := personError(t, "ca", "deploy", "web", "--image", "example.invalid/app", "--yes")
			if !strings.Contains(pe499.Message, "499") || !strings.Contains(pe499.Message, "Instance type by resources not found") {
				t.Errorf("ca deploy 499 (%s) lost status or verbatim cloud quote: %+v", lang, pe499)
			}
			if issue := cliLanguageIssue(lang, pe499.Reason, "error", pe499.Message, []string{"web", "example.invalid/app"}); issue != "" {
				t.Errorf("ca deploy 499 (%s) message %q: %s", lang, pe499.Message, issue)
			}
			if pe499.Hint != "" {
				if issue := cliLanguageIssue(lang, pe499.Reason, "hint", pe499.Hint, []string{"web", "example.invalid/app"}); issue != "" {
					t.Errorf("ca deploy 499 (%s) hint %q: %s", lang, pe499.Hint, issue)
				}
			}
		})
	}
}

func TestQA11_CLISegmentLanguageCheck(t *testing.T) {
	for _, tc := range []struct {
		name, reason, field, text string
		echoed                    []string
		want                      string
	}{
		{"empty-error-message", clerrors.CodeComposeInvalid, "error", "", nil, "missing Russian context"},
		{"whitespace-error-message", clerrors.CodeComposeInvalid, "error", "   ", nil, "missing Russian context"},
		{"bare-request-failed", clerrors.CodeComposeInvalid, "error", "Request failed", nil, "Request failed"},
		{"mixed-prefix-request-failed-compose", clerrors.CodeComposeInvalid, "error", "Request failed: в compose-файле ошибка YAML", nil, "Request failed"},
		{"mixed-wrapped-code-request-failed", clerrors.CodeComposeInvalid, "error", "Request failed: COMPOSE_INVALID: в compose-файле ошибка YAML", nil, "Request failed"},
		{"mixed-suffix-request-failed-compose", clerrors.CodeComposeInvalid, "error", "в compose-файле ошибка YAML: Request failed", nil, "Request failed"},
		{"mixed-inline-request-failed-compose", clerrors.CodeComposeInvalid, "error", "Ошибка Request failed в compose-файле", nil, "Request failed"},
		{"single-word-english-segment-compose", clerrors.CodeComposeInvalid, "error", "Failed: в compose-файле ошибка YAML", nil, "Failed"},
		{"bare-cloud-quote", clerrors.CodeNotFound, "error", "«Instance type by resources not found»", nil, "missing Russian context"},
		{"unquoted-cloud-reply", clerrors.CodeNotFound, "error", "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: Instance type by resources not found", nil, "Instance type by resources not found"},
		{"quoted-cloud-reply-in-ru-frame", clerrors.CodeNotFound, "error", "Cloud.ru отклонил запрос (container-apps API 499). Ответ облака: «Instance type by resources not found»", nil, ""},
		{"clean-ru-compose-error", clerrors.CodeComposeInvalid, "error", "в compose-файле ошибка YAML", nil, ""},
		{"command-only-hint", clerrors.CodeAuthFailed, "hint", "evo login", nil, ""},
		{"command-with-arg-hint", clerrors.CodeNotFound, "hint", "evo vm get my-vm", nil, ""},
		{"command-with-check-vm-name-hint", clerrors.CodeNotFound, "hint", "evo vm get check", nil, ""},
		{"command-with-flag-and-arg-hint", clerrors.CodeNotFound, "hint", "evo vm get web --json", nil, ""},
		{"command-with-bool-flag-true-hint", clerrors.CodeNotFound, "hint", "evo vm get web --json=true", nil, ""},
		{"command-with-bool-flag-false-hint", clerrors.CodeNotFound, "hint", "evo vm get web --json=false", nil, ""},
		{"command-with-global-flag-before-subcommand-hint", clerrors.CodeNotFound, "hint", "evo --json vm get web", nil, ""},
		{"command-with-profile-flag-space-value-hint", clerrors.CodeNotFound, "hint", "evo --profile default version", nil, ""},
		{"command-with-root-local-version-flag-rejected", clerrors.CodeNotFound, "hint", "evo --version vm get web", nil, "evo --version vm get web"},
		{"command-with-double-dash-h-flag-rejected", clerrors.CodeNotFound, "hint", "evo --h vm get expired", nil, "evo --h vm get expired"},
		{"command-with-help-false-missing-arg-rejected", clerrors.CodeNotFound, "hint", "evo --json vm get --help=false", nil, "evo --json vm get --help=false"},
		{"command-with-invalid-bool-flag-value-rejected", clerrors.CodeNotFound, "hint", "evo vm get web --json=expired", nil, "evo vm get web --json=expired"},
		{"command-with-unknown-flag-rejected", clerrors.CodeNotFound, "hint", "evo vm get web --format json", nil, "evo vm get web --format json"},
		{"command-with-numeric-long-flag-rejected", clerrors.CodeNotFound, "hint", "evo vm get --0", nil, "evo vm get --0"},
		{"command-with-numeric-short-flag-rejected", clerrors.CodeNotFound, "hint", "evo vm get -0", nil, "evo vm get -0"},
		{"command-with-empty-quoted-arg-rejected", clerrors.CodeNotFound, "hint", `evo vm get "" web`, nil, `evo vm get "" web`},
		{"ru-hint-with-backtick-extra-arg-rejected", clerrors.CodeNotFound, "hint", "Выполните `evo vm get web extra`", nil, "evo vm get web extra"},
		{"ru-hint-with-bare-extra-arg-rejected", clerrors.CodeNotFound, "hint", "Выполните evo vm get web extra", nil, "evo vm get web extra"},
		{"ru-hint-with-numeric-long-flag-rejected", clerrors.CodeNotFound, "hint", "Выполните evo vm get --0", nil, "evo vm get --0"},
		{"ru-hint-with-numeric-short-flag-rejected", clerrors.CodeNotFound, "hint", "Выполните evo vm get -0", nil, "evo vm get -0"},
		{"ru-hint-with-empty-quoted-arg-rejected", clerrors.CodeNotFound, "hint", "Выполните `evo vm get \"\" web`", nil, `evo vm get "" web`},
		{"bare-https-scheme-hint-rejected", clerrors.CodeAPIError, "hint", "https://", nil, "missing Russian context"},
		{"bare-http-scheme-hint-rejected", clerrors.CodeAPIError, "hint", "http://", nil, "missing Russian context"},
		{"https-empty-host-port-hint-rejected", clerrors.CodeAPIError, "hint", "https://:8080", nil, "missing Russian context"},
		{"https-invalid-query-escape-hint-rejected", clerrors.CodeAPIError, "hint", "https://console.cloud.ru/?q=%ZZ", nil, "missing Russian context"},
		{"https-invalid-path-escape-hint-rejected", clerrors.CodeAPIError, "hint", "https://console.cloud.ru/%ZZ", nil, "missing Russian context"},
		{"https-invalid-fragment-escape-hint-rejected", clerrors.CodeAPIError, "hint", "https://console.cloud.ru/#%ZZ", nil, "missing Russian context"},
		{"valid-https-url-hint-allowed", clerrors.CodeAPIError, "hint", "https://console.cloud.ru", nil, ""},
		{"valid-https-url-escaped-query-hint-allowed", clerrors.CodeAPIError, "hint", "https://console.cloud.ru/?q=%20#sec%201", nil, ""},
		{"ru-hint-with-invalid-bool-flag-command-rejected", clerrors.CodeNotFound, "hint", "Выполните evo --json=expired vm get web", nil, "evo --json=expired vm get web"},
		{"ru-hint-with-root-local-version-flag-rejected", clerrors.CodeNotFound, "hint", "Выполните evo --version vm get web", nil, "evo --version vm get web"},
		{"ru-hint-with-double-dash-h-rejected", clerrors.CodeNotFound, "hint", "Выполните evo --h vm get expired", nil, "evo --h vm get expired"},
		{"ru-hint-with-help-false-missing-arg-rejected", clerrors.CodeNotFound, "hint", "Выполните evo --json vm get --help=false", nil, "evo --json vm get --help=false"},
		{"ru-hint-with-profile-space-value-allowed", clerrors.CodeNotFound, "hint", "Выполните evo --profile default version", nil, ""},
		{"ru-hint-with-profile-equals-value-allowed", clerrors.CodeNotFound, "hint", "Выполните evo --profile=default version", nil, ""},
		{"command-from-root-ar-hint", clerrors.CodeNotFound, "hint", "evo ar get my-registry", nil, ""},
		{"empty-hint-rejected", clerrors.CodeUsage, "hint", "", nil, "missing Russian context"},
		{"whitespace-hint-rejected", clerrors.CodeUsage, "hint", "   ", nil, "missing Russian context"},
		{"call-tools-prose-hint-with-cli-argv", clerrors.CodeUsage, "hint", "call tools", []string{"tools", "call", "image_get"}, "call tools"},
		{"command-no-args-with-extra-word-expired", clerrors.CodeAuthFailed, "hint", "evo login expired", nil, "evo login expired"},
		{"command-followed-by-prose-hint", clerrors.CodeAuthFailed, "hint", "evo login failed", nil, "evo login failed"},
		{"command-followed-by-two-word-prose-hint", clerrors.CodeAuthFailed, "hint", "evo login and retry", nil, "evo login and retry"},
		{"english-hint", clerrors.CodeComposeInvalid, "hint", "Request failed", nil, "Request failed"},
		{"usage-http-marker-does-not-hide-english-in-ru", clerrors.CodeUsage, "error", "укажите image или image_id, не оба: HTTP 403: Request failed", nil, "Request failed"},
		{"usage-lowercase-en-before-http-ru", clerrors.CodeUsage, "error", "укажите image или image_id, не оба: denied: HTTP 403: повторите запрос", nil, "denied"},
		{"usage-lowercase-en-after-http-ru", clerrors.CodeUsage, "error", "укажите image или image_id, не оба: HTTP 403: denied", nil, "denied"},
		{"usage-lowercase-en-standalone-ru", clerrors.CodeUsage, "error", "укажите image или image_id, не оба: denied", nil, "denied"},
		{"usage-lowercase-en-before-iam-api-ru", clerrors.CodeUsage, "error", "denied: IAM API: укажите image или image_id, не оба", nil, "denied"},
		{"usage-lowercase-en-before-ru", clerrors.CodeUsage, "error", "denied: укажите image или image_id, не оба", nil, "denied"},
		{"usage-command-prefix-before-ru", clerrors.CodeUsage, "error", "doctor: не прошли проверки: 1", nil, ""},
		{"usage-flag-prefix-before-ru", clerrors.CodeUsage, "error", "--image-id: укажите image или image_id, не оба", nil, ""},
		{"usage-snake-prefix-before-ru", clerrors.CodeUsage, "error", "image_id: укажите image или image_id, не оба", nil, ""},
		{"usage-uuid-prefix-before-ru", clerrors.CodeUsage, "error", "00000000-0000-4000-8000-000000000001: укажите image или image_id, не оба", nil, ""},
		{"api-error-iam-label-ru", clerrors.CodeAPIError, "error", "IAM API: Не удалось проверить ключ: HTTP 500: fixture", nil, ""},
		{"api-error-iam-label-english-prefix-ru", clerrors.CodeAPIError, "error", "denied: IAM API: Не удалось проверить ключ: HTTP 500: fixture", nil, "denied"},
		{"api-error-request-api-label-rejected", clerrors.CodeAPIError, "error", "Request API: Ошибка: HTTP 500: fixture", nil, "Request API"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cliLanguageIssue(i18n.RU, tc.reason, tc.field, tc.text, tc.echoed); got != tc.want {
				t.Errorf("%s (%q): got %q, want %q", tc.name, tc.text, got, tc.want)
			}
		})
	}
	argNames := cliCallArgNames([]string{"tools", "call", "dns_zone_create", "--arg", "domain=example.com.", "--arg", "type=bogus"})
	if got := cliLanguageIssueWithArgs(i18n.RU, clerrors.CodeUsage, "error", "type: значение не входит в список: public, private", nil, argNames); got != "" {
		t.Errorf("CLI argument prefix before Cyrillic must be allowed, got %q", got)
	}
	if got := cliLanguageIssueWithArgs(i18n.RU, clerrors.CodeUsage, "error", "denied: значение не входит в список: public, private", nil, argNames); got != "denied" {
		t.Errorf("CLI untranslated lowercase prefix before Cyrillic must fail, got %q", got)
	}
	if got := cliLanguageIssue(i18n.EN, clerrors.CodeComposeInvalid, "error", "", nil); got == "" {
		t.Error("EN empty error message must fail")
	}
	if got := cliLanguageIssue(i18n.EN, clerrors.CodeUsage, "hint", "   ", nil); got == "" {
		t.Error("EN whitespace-only hint must fail")
	}
	if got := cliLanguageIssue(i18n.EN, clerrors.CodeUsage, "error", "pass image or image_id, not both: HTTP 403: Повторите запрос", nil); got != "cyrillic" {
		t.Errorf("EN USAGE error with HTTP marker and Cyrillic tail must fail with cyrillic, got %q", got)
	}
}
