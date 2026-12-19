// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package agentconf

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"reflect"
	"slices"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// jsonIndent is the indentation of a JSON file evo creates, and of one whose
// own indentation cannot be told (its root object is empty).
const jsonIndent = "  "

// JSONDocument is a new JSON file holding only the entry, at servers.name
// (servers may be a dot-separated object path, e.g. "mcp.servers"):
// what --print shows and what an absent or empty file becomes.
func JSONDocument(servers, name string, e Entry) []byte {
	v := Entry{{name, e}}
	keys := strings.Split(servers, ".")
	for i := len(keys) - 1; i >= 0; i-- {
		v = Entry{{keys[i], v}}
	}
	b, _ := marshalJSON(v, "", jsonIndent)
	return append(b, '\n')
}

// JSON puts the entry at servers.name of the JSON object old (e.g.
// mcpServers.evo or mcp.servers.evo; servers may be a dot-separated object
// path). An absent parent or servers object is added at the end of its
// enclosing object, an absent entry at the end of the servers object, an entry
// already there is replaced in place; the rest of the file keeps its bytes,
// and what is added follows the file's indentation and line endings. Only the
// keys evo writes (owned, see ownedSet) are compared and replaced: the entry
// becomes evo's keys, then the user's keys it had (keeping any JSONC comments
// attached to those user keys). With comments the file may have // and /* */
// comments and trailing commas (JSONC, as VS Code and OpenCode read their
// files).
func JSON(old []byte, servers, name string, e Entry, owned []string, comments bool) (Result, error) {
	if len(bytes.TrimSpace(old)) == 0 {
		return Result{Data: JSONDocument(servers, name, e), State: Added}, nil
	}
	d, so, em, err := parseJSONTarget(old, servers, name, comments)
	if err != nil {
		return Result{}, err
	}
	if so == nil {
		return d.insertMissingPath(servers, name, e), nil
	}
	if em == nil {
		return Result{Data: d.insert(*so, name, e), State: Added}, nil
	}
	own := ownedSet(e, owned)
	keep, err := d.usersKeys(em, own)
	switch {
	case err != nil:
		return Result{}, err
	case sameJSON(d.src[em.valStart:em.valEnd], e, own):
		return Result{Data: old, State: Same}, nil
	}
	tail := d.objectTrailingComments(em, own)
	return Result{Data: d.replace(em, e, keep, tail), State: Replaced}, nil
}

// PairedResult describes the outcome of merging into target when an optional
// lower-precedence base file in the same directory (e.g. opencode.json beside
// opencode.jsonc) may already define the entry.
type PairedResult struct {
	Result
	PlainData      []byte // target merged with e alone, without base's user keys
	BaseSame       bool   // target lacks the entry and base already has the exact same entry
	BaseConflict   bool   // target lacks the entry and base has a different entry
	BaseCopiedKeys bool   // Result.Data carries user keys copied from base
	BaseCopiedEnv  bool   // Result.Data carries an environment/env key copied from base
}

// JSONPaired merges e into target while also validating base (when baseExists)
// with the same rules as target. When target lacks servers.name and base
// defines it:
//   - if base's entry matches e exactly (with no extra user keys), BaseSame is
//     true so neither file needs to be rewritten;
//   - if base's entry differs (different owned keys or additional user keys
//     such as disabled or environment), BaseConflict is true and Result.Data
//     writes e plus base's valid user keys into target.
//
// The returned bool fromBase reports whether a non-nil error came from base
// rather than target.
func JSONPaired(target, base []byte, baseExists bool, servers, name string, e Entry, owned []string, comments bool) (PairedResult, bool, error) {
	r, err := JSON(target, servers, name, e, owned, comments)
	if err != nil {
		return PairedResult{}, false, err
	}
	if !baseExists || len(bytes.TrimSpace(base)) == 0 {
		return PairedResult{Result: r}, false, nil
	}
	bd, bso, bem, err := parseJSONTarget(base, servers, name, comments)
	if err != nil {
		return PairedResult{}, true, err
	}
	if bso == nil || bem == nil {
		return PairedResult{Result: r}, false, nil
	}
	own := ownedSet(e, owned)
	keep, err := bd.usersKeys(bem, own)
	if err != nil {
		return PairedResult{}, true, err
	}
	if r.State != Added {
		return PairedResult{Result: r}, false, nil
	}
	if sameJSONExact(bd.src[bem.valStart:bem.valEnd], e) {
		return PairedResult{Result: Result{Data: base, State: Same}, BaseSame: true}, false, nil
	}
	merged := slices.Clone(e)
	copiedEnv := false
	for _, km := range keep {
		raw := bytes.Clone(bd.src[km.valStart:km.valEnd])
		merged = append(merged, Field{Key: km.key, Value: json.RawMessage(raw)})
		if isSecretMapKey(km.key) {
			copiedEnv = true
		}
	}
	tr, err := JSON(target, servers, name, merged, owned, comments)
	if err != nil {
		return PairedResult{}, false, err
	}
	return PairedResult{
		Result:         tr,
		PlainData:      r.Data,
		BaseConflict:   true,
		BaseCopiedKeys: len(keep) > 0,
		BaseCopiedEnv:  copiedEnv,
	}, false, nil
}

func isSecretMapKey(key string) bool {
	return key == "environment" || key == "env"
}

// RedactJSONSecrets returns a copy of data with values under secret-bearing
// map keys ("environment", "env") anywhere in the JSON document replaced with
// "[redacted]" for safe display in diffs and previews (including neighboring
// server entries that appear in diff context). If data is empty, invalid JSON,
// or contains no such keys, data is returned unchanged.
func RedactJSONSecrets(data []byte, _, _ string, comments bool) []byte {
	if len(bytes.TrimSpace(data)) == 0 {
		return data
	}
	body, bom := bytes.CutPrefix(data, []byte("\xef\xbb\xbf"))
	src := body
	if comments {
		var err error
		if src, err = stripComments(body); err != nil {
			return data
		}
	}
	if err := checkJSONObject(src); err != nil {
		return data
	}
	d := &jsonDoc{old: body, src: src, nl: newline(body)}
	var spans []byteSpan
	d.collectSecretSpans(d.space(0), &spans)
	if len(spans) == 0 {
		return data
	}
	out := bytes.Clone(body)
	for i := len(spans) - 1; i >= 0; i-- {
		out = splice(out, spans[i].from, spans[i].to, `"[redacted]"`)
	}
	if bom {
		out = append([]byte("\xef\xbb\xbf"), out...)
	}
	return out
}

type byteSpan struct{ from, to int }

// collectSecretSpans walks the JSON value at pos in document order and records
// non-overlapping value spans under every "environment" or "env" object member.
func (d *jsonDoc) collectSecretSpans(pos int, spans *[]byteSpan) {
	switch d.src[pos] {
	case '{':
		o := d.object(pos)
		for _, mm := range o.members {
			if isSecretMapKey(mm.key) {
				if d.src[mm.valStart] == '{' {
					sub := d.object(mm.valStart)
					for _, sm := range sub.members {
						*spans = append(*spans, byteSpan{from: sm.valStart, to: sm.valEnd})
					}
				} else {
					*spans = append(*spans, byteSpan{from: mm.valStart, to: mm.valEnd})
				}
				continue
			}
			d.collectSecretSpans(mm.valStart, spans)
		}
	case '[':
		i := d.space(pos + 1)
		for d.src[i] != ']' {
			d.collectSecretSpans(i, spans)
			i = d.space(d.skipValue(i))
			if d.src[i] == ',' {
				i = d.space(i + 1)
			}
		}
	}
}

// parseJSONTarget validates old and locates the servers object (nil when one of
// the path objects is absent) and the named entry member inside it (nil when
// absent).
func parseJSONTarget(old []byte, servers, name string, comments bool) (*jsonDoc, *jsonObject, *jsonMember, error) {
	src := old
	if comments {
		var err error
		if src, err = stripComments(old); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := checkJSONObject(src); err != nil {
		return nil, nil, nil, err
	}
	d := &jsonDoc{old: old, src: src, nl: newline(old)}
	root := d.object(d.space(0))
	d.layout(root)

	so := root
	for _, key := range strings.Split(servers, ".") {
		sm, err := d.only(so, key)
		if err != nil {
			return nil, nil, nil, err
		}
		if sm == nil {
			return d, nil, nil, nil
		}
		if src[sm.valStart] != '{' {
			return nil, nil, nil, errorAt(old, sm.valStart, i18n.Tf("%q is not an object", "%q — не объект", key))
		}
		so = d.object(sm.valStart)
	}
	em, err := d.only(so, name)
	if err != nil {
		return nil, nil, nil, err
	}
	return d, &so, em, nil
}

func (d *jsonDoc) insertMissingPath(servers, name string, e Entry) Result {
	keys := strings.Split(servers, ".")
	so := d.object(d.space(0))
	for idx, key := range keys {
		sm, _ := d.only(so, key)
		if sm == nil {
			sub := Entry{{name, e}}
			for j := len(keys) - 1; j > idx; j-- {
				sub = Entry{{keys[j], sub}}
			}
			return Result{Data: d.insert(so, key, sub), State: Added}
		}
		so = d.object(sm.valStart)
	}
	return Result{Data: d.insert(so, name, e), State: Added}
}

// keptMember is a user-owned member of a replaced entry, together with the
// leading bytes before its key and the trailing inline comment span after its
// value so comments around the key and value survive replacement.
type keptMember struct {
	jsonMember
	leadStart int
	tailEnd   int
	tailLine  bool // tailEnd ends at a // line comment
	tailComma bool // old[valEnd:tailEnd] already includes the "," separator
}

// usersKeys are the members of the entry m that are not evo's; none when the
// entry is not an object. A duplicate key anywhere inside the entry (including
// nested objects such as environment, or objects inside an array entry) is
// refused.
func (d *jsonDoc) usersKeys(m *jsonMember, own map[string]bool) ([]keptMember, error) {
	if d.src[m.valStart] != '{' {
		if err := d.checkValueDuplicates(m.valStart); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var keep []keptMember
	o := d.object(m.valStart)
	seen := make(map[string]struct{}, len(o.members))
	for i, mm := range o.members {
		if _, dup := seen[mm.key]; dup {
			return nil, errorAt(d.old, mm.keyStart, i18n.Tf("key %q appears twice", "ключ %q встречается дважды", mm.key))
		}
		seen[mm.key] = struct{}{}
		if err := d.checkValueDuplicates(mm.valStart); err != nil {
			return nil, err
		}
		if own[mm.key] {
			continue
		}
		leadStart := o.open + 1
		if i > 0 {
			p := o.members[i-1].valEnd
			for p < mm.keyStart && d.src[p] != ',' {
				p++
			}
			if p < mm.keyStart && d.src[p] == ',' {
				p++
			}
			if !own[o.members[i-1].key] && len(keep) > 0 && keep[len(keep)-1].tailEnd > p {
				p = keep[len(keep)-1].tailEnd
			}
			leadStart = p
		}
		limit := o.close
		atClose := true
		if i+1 < len(o.members) {
			limit = o.members[i+1].keyStart
			atClose = false
		}
		tailEnd, tailLine, tailComma := d.tailEnd(mm.valEnd, limit, atClose)
		keep = append(keep, keptMember{jsonMember: mm, leadStart: leadStart, tailEnd: tailEnd, tailLine: tailLine, tailComma: tailComma})
	}
	return keep, nil
}

// checkValueDuplicates recursively refuses duplicate keys in any JSON object
// inside the value starting at pos (including objects nested inside arrays).
func (d *jsonDoc) checkValueDuplicates(pos int) error {
	switch d.src[pos] {
	case '{':
		o := d.object(pos)
		seen := make(map[string]struct{}, len(o.members))
		for _, mm := range o.members {
			if _, dup := seen[mm.key]; dup {
				return errorAt(d.old, mm.keyStart, i18n.Tf("key %q appears twice", "ключ %q встречается дважды", mm.key))
			}
			seen[mm.key] = struct{}{}
			if err := d.checkValueDuplicates(mm.valStart); err != nil {
				return err
			}
		}
	case '[':
		i := d.space(pos + 1)
		for d.src[i] != ']' {
			if err := d.checkValueDuplicates(i); err != nil {
				return err
			}
			i = d.space(d.skipValue(i))
			if d.src[i] == ',' {
				i = d.space(i + 1)
			}
		}
	}
	return nil
}

// trailingComment holds any JSONC comments between the last owned member of an
// entry object (or the opening brace of an empty entry object) and its closing
// brace "}", so replacing the entry preserves them.
type trailingComment struct {
	text      string
	onNewLine bool
	endsLine  bool
}

func (d *jsonDoc) objectTrailingComments(m *jsonMember, own map[string]bool) trailingComment {
	if d.src[m.valStart] != '{' {
		return trailingComment{}
	}
	o := d.object(m.valStart)
	var from int
	if len(o.members) == 0 {
		from = o.open + 1
	} else {
		last := o.members[len(o.members)-1]
		if !own[last.key] {
			return trailingComment{}
		}
		from = last.valEnd
	}
	return d.trailingComments(from, o.close)
}

func (d *jsonDoc) trailingComments(from, closePos int) trailingComment {
	firstComment := -1
	lastEnd := -1
	endsLine := false
	commaPos := -1

	p := from
	for p < closePos {
		switch {
		case d.old[p] == ' ' || d.old[p] == '\t' || d.old[p] == '\r' || d.old[p] == '\n':
			p++
		case d.old[p] == ',' && commaPos < 0:
			commaPos = p
			p++
		case bytes.HasPrefix(d.old[p:], []byte("/*")):
			closeIdx := bytes.Index(d.old[p+2:closePos], []byte("*/"))
			if closeIdx < 0 {
				return trailingComment{}
			}
			if firstComment < 0 {
				firstComment = p
			}
			p += 2 + closeIdx + 2
			lastEnd = p
			endsLine = false
		case bytes.HasPrefix(d.old[p:], []byte("//")):
			if firstComment < 0 {
				firstComment = p
			}
			nl := bytes.IndexByte(d.old[p:closePos], '\n')
			if nl < 0 {
				lastEnd = closePos
				endsLine = true
				p = closePos
			} else {
				cEnd := p + nl
				if cEnd > p && d.old[cEnd-1] == '\r' {
					cEnd--
				}
				lastEnd = cEnd
				endsLine = true
				p += nl + 1
			}
		default:
			return trailingComment{}
		}
	}
	if firstComment < 0 {
		return trailingComment{}
	}
	start := firstComment
	onNewLine := false
	if nl := bytes.LastIndexByte(d.old[from:firstComment], '\n'); nl >= 0 {
		start = from + nl + 1
		onNewLine = true
	}
	var text string
	if commaPos >= start && commaPos < lastEnd {
		text = string(d.old[start:commaPos]) + string(d.old[commaPos+1:lastEnd])
	} else {
		text = string(d.old[start:lastEnd])
	}
	return trailingComment{text: text, onNewLine: onNewLine, endsLine: endsLine}
}

// checkJSONObject refuses src that is not one valid JSON object, naming the
// place encoding/json stopped at.
func checkJSONObject(src []byte) error {
	var v any
	if err := json.Unmarshal(src, &v); err != nil {
		var syn *json.SyntaxError
		if stderrors.As(err, &syn) {
			return errorAt(src, int(syn.Offset)-1, i18n.Tf("invalid JSON: %v", "неверный JSON: %v", syn))
		}
		return &FileError{Msg: i18n.Tf("invalid JSON: %v", "неверный JSON: %v", err)}
	}
	if _, ok := v.(map[string]any); !ok {
		return errorAt(src, len(src)-len(bytes.TrimLeft(src, " \t\r\n")), i18n.T("the file is not a JSON object", "файл — не объект JSON"))
	}
	return nil
}

// sameJSON reports whether evo's keys (own) of the JSON value raw are the
// entry, by value: key order, layout and the user's keys do not count.
func sameJSON(raw []byte, e Entry, own map[string]bool) bool {
	var v any
	return json.Unmarshal(raw, &v) == nil && reflect.DeepEqual(ownedPart(v, own), any(e.plain()))
}

// sameJSONExact reports whether the JSON value raw equals e exactly, with no
// extra user keys (key order and layout do not count).
func sameJSONExact(raw []byte, e Entry) bool {
	var v any
	return json.Unmarshal(raw, &v) == nil && reflect.DeepEqual(v, any(e.plain()))
}

// jsonDoc is a JSON file being edited: old as read, src the same bytes with
// comments blanked out (equal offsets), which are known to be valid JSON.
type jsonDoc struct {
	old, src []byte
	nl       string
	pretty   bool   // members start lines (else the file is on one line)
	unit     string // one level of indentation
}

type jsonMember struct {
	key                                  string
	keyStart, colonEnd, valStart, valEnd int
}

type jsonObject struct {
	open, close int
	members     []jsonMember
}

// object reads the members of the object whose "{" is at open.
func (d *jsonDoc) object(open int) jsonObject {
	o := jsonObject{open: open}
	i := d.space(open + 1)
	for d.src[i] != '}' {
		ks := i
		ke := d.skipString(ks)
		var key string
		_ = json.Unmarshal(d.src[ks:ke], &key)
		colon := d.space(ke)
		vs := d.space(colon + 1) // past ":"
		ve := d.skipValue(vs)
		o.members = append(o.members, jsonMember{key: key, keyStart: ks, colonEnd: colon + 1, valStart: vs, valEnd: ve})
		i = d.space(ve)
		if d.src[i] == ',' {
			i = d.space(i + 1)
		}
	}
	o.close = i
	return o
}

// only returns the member named key, nil when there is none; a key that is
// there twice is refused: parsers differ on which one counts.
func (d *jsonDoc) only(o jsonObject, key string) (*jsonMember, error) {
	var found *jsonMember
	for i := range o.members {
		if o.members[i].key != key {
			continue
		}
		if found != nil {
			return nil, errorAt(d.old, o.members[i].keyStart, i18n.Tf("key %q appears twice", "ключ %q встречается дважды", key))
		}
		found = &o.members[i]
	}
	return found, nil
}

// layout learns the file's style from its root object: whether members
// start lines and by how much the first one is indented.
func (d *jsonDoc) layout(root jsonObject) {
	d.pretty, d.unit = true, jsonIndent
	if len(root.members) == 0 {
		return
	}
	ind, ok := d.lineIndent(root.members[0].keyStart)
	d.pretty = ok
	if ok && ind != "" {
		d.unit = ind
	}
}

// insert adds the member key: value at the end of the object o.
func (d *jsonDoc) insert(o jsonObject, key string, value any) []byte {
	if n := len(o.members); n > 0 {
		last := o.members[n-1]
		if ind, ok := d.lineIndent(last.keyStart); ok {
			return splice(d.old, last.valEnd, last.valEnd, ","+d.nl+ind+d.member(key, value, ind, true))
		}
		return splice(d.old, last.valEnd, last.valEnd, ","+d.member(key, value, "", false))
	}
	if !d.pretty {
		return splice(d.old, o.open+1, o.open+1, d.member(key, value, "", false))
	}
	lead := d.lineLead(o.open)
	ind := lead + d.unit
	text := d.nl + ind + d.member(key, value, ind, true)
	if !bytes.Contains(d.old[o.open+1:o.close], []byte("\n")) {
		text += d.nl + lead // "{}" becomes "{\n  …\n}"
	}
	return splice(d.old, o.open+1, o.open+1, text)
}

// replace puts the entry (followed by any kept user members and their JSONC
// comments, plus any trailing comments before "}") in place of the value of
// the member m.
func (d *jsonDoc) replace(m *jsonMember, e Entry, keep []keptMember, tail trailingComment) []byte {
	ind, ok := d.lineIndent(m.keyStart)
	base := d.value(e, ind, ok)
	if len(keep) == 0 && tail.text == "" {
		return splice(d.old, m.valStart, m.valEnd, base)
	}
	if !ok {
		prefix := base[:len(base)-1]
		prevTailLine := false
		prevTailComma := false
		for i, km := range keep {
			hasNext := i+1 < len(keep)
			embedNextComma := hasNext && km.tailLine && !km.tailComma
			sep := ","
			if len(e) == 0 && i == 0 {
				sep = ""
			} else if prevTailLine {
				sep = d.nl
			} else if prevTailComma {
				sep = ""
			}
			if d.hasComment(km.leadStart, km.keyStart) {
				lead := string(d.old[km.leadStart:km.keyStart])
				if prevTailLine {
					lead = strings.TrimPrefix(strings.TrimPrefix(lead, "\r\n"), "\n")
				}
				sep += lead
			}
			prefix += sep + d.keptText(km, "", false, embedNextComma)
			prevTailLine = km.tailLine
			prevTailComma = km.tailComma || embedNextComma
		}
		if tail.text != "" {
			if tail.onNewLine || prevTailLine {
				prefix += d.nl + tail.text
			} else {
				prefix += " " + tail.text
			}
			prevTailLine = tail.endsLine
		}
		if prevTailLine {
			prefix += d.nl
		}
		return splice(d.old, m.valStart, m.valEnd, prefix+"}")
	}
	suffix := d.nl + ind + "}"
	prefix := "{"
	if len(e) > 0 {
		prefix = strings.TrimSuffix(base, suffix)
	}
	memberInd := ind + d.unit
	comma := ","
	if len(e) == 0 {
		comma = ""
	}
	for i, km := range keep {
		hasNext := i+1 < len(keep)
		embedNextComma := hasNext && km.tailLine && !km.tailComma
		prefix += d.prettyLead(km.leadStart, km.keyStart, comma, memberInd) + d.keptText(km, memberInd, true, embedNextComma)
		if embedNextComma || km.tailComma {
			comma = ""
		} else {
			comma = ","
		}
	}
	if tail.text != "" {
		if tail.onNewLine {
			prefix += d.nl + tail.text
		} else {
			prefix += d.nl + memberInd + tail.text
		}
	}
	return splice(d.old, m.valStart, m.valEnd, prefix+suffix)
}

// hasComment reports whether old[from:to] had a JSONC comment or trailing comma
// blanked out in src.
func (d *jsonDoc) hasComment(from, to int) bool {
	return !bytes.Equal(d.old[from:to], d.src[from:to])
}

// tailEnd returns the offset after any comments following valEnd (on the same
// line before/after "," when followed by another member, or across trailing
// comment lines before "}" when atClose is true), whether it ends at a // line
// comment, and whether old[valEnd:end] already includes the member's ",".
func (d *jsonDoc) tailEnd(valEnd, limit int, atClose bool) (int, bool, bool) {
	scan := func(p int, multiline bool) (end int, line bool, next int) {
		end = p
		for p < limit {
			switch {
			case d.old[p] == ' ' || d.old[p] == '\t':
				p++
			case multiline && (d.old[p] == '\r' || d.old[p] == '\n'):
				p++
			case bytes.HasPrefix(d.old[p:], []byte("/*")):
				closeIdx := bytes.Index(d.old[p+2:limit], []byte("*/"))
				if closeIdx < 0 {
					return end, line, p
				}
				p += 2 + closeIdx + 2
				end = p
				line = false
			case bytes.HasPrefix(d.old[p:], []byte("//")):
				nl := bytes.IndexByte(d.old[p:limit], '\n')
				if nl < 0 {
					return limit, true, limit
				}
				cEnd := p + nl
				if cEnd > p && d.old[cEnd-1] == '\r' {
					cEnd--
				}
				end = cEnd
				line = true
				if !multiline {
					return end, true, limit
				}
				p += nl + 1
			default:
				return end, line, p
			}
		}
		return end, line, p
	}
	end, line, commaIdx := scan(valEnd, atClose)
	if commaIdx >= limit || d.old[commaIdx] != ',' {
		return end, line, false
	}
	postEnd, postLine, _ := scan(commaIdx+1, atClose)
	if postEnd > commaIdx+1 {
		return postEnd, postLine, true
	}
	return end, line, false
}

// prettyLead formats the separator, newline, any preserved comment before a
// kept user member, and the indentation before its key. Because [from:to] lies
// strictly between "," (or "{") and the member's opening quote, src[from:to] is
// pure whitespace and old[from:to] holds only whitespace and complete JSONC
// comments.
func (d *jsonDoc) prettyLead(from, to int, comma, memberInd string) string {
	if !d.hasComment(from, to) {
		return comma + d.nl + memberInd
	}
	trimmed := strings.TrimLeft(string(d.old[from:to]), " \t")
	if strings.HasPrefix(trimmed, "\r\n") {
		return comma + d.nl + trimmed[2:]
	}
	if strings.HasPrefix(trimmed, "\n") {
		return comma + d.nl + trimmed[1:]
	}
	return comma + d.nl + memberInd + trimmed
}

// keptText renders a kept user member, preserving comments between its key and
// ":", between ":" and its value, inside its value, and after its value (or on
// the same line after ",") when present.
func (d *jsonDoc) keptText(km keptMember, ind string, pretty, embedNextComma bool) string {
	if d.hasComment(km.keyStart, km.tailEnd) {
		if embedNextComma {
			return string(d.old[km.keyStart:km.valEnd]) + "," + string(d.old[km.valEnd:km.tailEnd])
		}
		return string(d.old[km.keyStart:km.tailEnd])
	}
	return d.member(km.key, json.RawMessage(d.src[km.valStart:km.valEnd]), ind, pretty)
}

// member is `"key": value`, the value laid out at the indentation ind, or
// on one line where the object around it is.
func (d *jsonDoc) member(key string, value any, ind string, pretty bool) string {
	k, _ := marshalJSON(key, "", "")
	sep := ": "
	if !pretty {
		sep = ":"
	}
	return string(k) + sep + d.value(value, ind, pretty)
}

func (d *jsonDoc) value(v any, ind string, pretty bool) string {
	if !pretty {
		b, _ := marshalJSON(v, "", "")
		return string(b)
	}
	b, _ := marshalJSON(v, ind, d.unit)
	return strings.ReplaceAll(string(b), "\n", d.nl)
}

// lineIndent is the whitespace before pos on its line, and whether only
// whitespace is there (pos starts the line's content).
func (d *jsonDoc) lineIndent(pos int) (string, bool) {
	j := pos
	for j > 0 && (d.old[j-1] == ' ' || d.old[j-1] == '\t') {
		j--
	}
	if j > 0 && d.old[j-1] != '\n' {
		return "", false
	}
	return string(d.old[j:pos]), true
}

// lineLead is the leading whitespace of the line holding pos.
func (d *jsonDoc) lineLead(pos int) string {
	start := bytes.LastIndexByte(d.old[:pos], '\n') + 1
	end := start
	for end < pos && (d.old[end] == ' ' || d.old[end] == '\t') {
		end++
	}
	return string(d.old[start:end])
}

func (d *jsonDoc) space(i int) int {
	for i < len(d.src) && (d.src[i] == ' ' || d.src[i] == '\t' || d.src[i] == '\r' || d.src[i] == '\n') {
		i++
	}
	return i
}

// skipString returns the offset after the string starting at i.
func (d *jsonDoc) skipString(i int) int {
	for j := i + 1; j < len(d.src); j++ {
		switch d.src[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(d.src)
}

// skipValue returns the offset after the value starting at i.
func (d *jsonDoc) skipValue(i int) int {
	switch d.src[i] {
	case '"':
		return d.skipString(i)
	case '{', '[':
		depth := 0
		for j := i; j < len(d.src); j++ {
			switch d.src[j] {
			case '"':
				j = d.skipString(j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
		}
		return len(d.src)
	}
	j := i
	for j < len(d.src) && !strings.ContainsRune(",}] \t\r\n", rune(d.src[j])) {
		j++
	}
	return j
}

// stripComments blanks out the comments and trailing commas of a JSONC
// file with spaces, keeping line breaks, so offsets and positions in the
// result are those of data.
func stripComments(data []byte) ([]byte, error) {
	src := bytes.Clone(data)
	blank := func(from, to int) {
		for k := from; k < to; k++ {
			if src[k] != '\n' && src[k] != '\r' {
				src[k] = ' '
			}
		}
	}
	var commas []int
	for i := 0; i < len(src); i++ {
		switch {
		case src[i] == '"':
			for i++; i < len(src) && src[i] != '"'; i++ {
				if src[i] == '\\' {
					i++
				}
			}
		case src[i] == ',':
			commas = append(commas, i)
		case bytes.HasPrefix(src[i:], []byte("//")):
			end := bytes.IndexByte(src[i:], '\n')
			if end < 0 {
				end = len(src) - i
			}
			blank(i, i+end)
			i += end - 1
		case bytes.HasPrefix(src[i:], []byte("/*")):
			end := bytes.Index(src[i+2:], []byte("*/"))
			if end < 0 {
				return nil, errorAt(data, i, i18n.T("unterminated /* comment", "комментарий /* не закрыт"))
			}
			blank(i, i+2+end+2)
			i += 2 + end + 1
		}
	}
	for _, c := range commas {
		next := c + 1
		for next < len(src) && strings.ContainsRune(" \t\r\n", rune(src[next])) {
			next++
		}
		if next < len(src) && (src[next] == '}' || src[next] == ']') {
			src[c] = ' '
		}
	}
	return src, nil
}
