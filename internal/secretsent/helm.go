// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secretsent

import (
	"cmp"
	"io"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// RedactedMask replaces exact occurrences of secret values passed to helm or
// kubectl when those values appear in the command's output (#2465).
const RedactedMask = "[redacted]"

// HelmValues extracts secret scalar values and URL userinfo passwords from
// k8s_helm's values YAML, --set overrides and repo_url (#2465). It shares the
// credential-key rules with HTTP result redaction (Fields, NonSecretFields,
// PairSecret) and additionally extracts the password part of any
// scheme://[user]:pass@host URL under any key.
func HelmValues(values string, sets []string, repoURL string) []string {
	c := valCollector{seen: map[string]bool{}}
	c.addURLs(repoURL)
	if values != "" {
		c.addURLs(values)
		dec := yaml.NewDecoder(strings.NewReader(values))
		broken := false
		for {
			var doc yaml.Node
			err := dec.Decode(&doc)
			if err == io.EOF {
				break
			}
			if err != nil {
				broken = true
				break
			}
			c.walkYAML(&doc, false, map[*yaml.Node]bool{})
		}
		if broken {
			c.scanBrokenYAML(values)
		}
	}
	c.collectSets(sets)
	return c.list()
}

// kubectlValueLongFlags are long kubectl flags that consume the next word when
// passed without '=' (so "-n set" or "--namespace set" does not read as the
// "set" subcommand).
var kubectlValueLongFlags = map[string]bool{
	"as": true, "as-group": true, "as-uid": true, "cache-dir": true,
	"certificate-authority": true, "client-certificate": true, "client-key": true,
	"cluster": true, "container": true, "context": true, "field-selector": true,
	"filename": true, "for": true, "from": true, "grace-period": true,
	"image": true, "kubeconfig": true, "kuberc": true, "kustomize": true,
	"log-dir": true, "log-file": true, "namespace": true, "output": true,
	"output-directory": true, "overrides": true, "password": true, "prefix": true,
	"profile": true, "profile-output": true, "request-timeout": true,
	"selector": true, "server": true, "serviceaccount": true, "template": true,
	"timeout": true, "tls-server-name": true, "token": true, "user": true,
	"username": true, "v": true, "vmodule": true,
}

// kubectlValueShortFlags are one-letter kubectl flags that consume the rest of
// their cluster or the next argument as their value.
const kubectlValueShortFlags = "nlLcosvkf"

// KubectlValues extracts secret scalar values and URL userinfo passwords from
// kubectl arguments (--from-literal, --env, --set, --set-string,
// --docker-password, "set env" after any flags, and URLs with userinfo).
// Unlike HelmValues, kubectl arguments do not split values on commas or braces:
// everything after the first '=' is taken whole (#2465).
func KubectlValues(fields []string) []string {
	c := valCollector{seen: map[string]bool{}}
	var posWords []string
	inSetEnv := false
	afterDash := false
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if !afterDash && f == "--" {
			afterDash = true
			continue
		}
		c.addURLs(f)
		if !afterDash && strings.HasPrefix(f, "--") {
			name, val, hasVal := strings.Cut(strings.TrimLeft(f, "-"), "=")
			name = strings.ReplaceAll(name, "_", "-")
			switch name {
			case "docker-password":
				if !hasVal && i+1 < len(fields) && fields[i+1] != "--" {
					i++
					val = fields[i]
					c.addURLs(val)
				}
				c.add(val)
			case "from-literal", "env", "set", "set-string":
				if !hasVal && i+1 < len(fields) && fields[i+1] != "--" {
					i++
					val = fields[i]
					c.addURLs(val)
				}
				c.collectLiteralKV(val)
			default:
				if !hasVal && kubectlValueLongFlags[name] && i+1 < len(fields) && fields[i+1] != "--" {
					i++
					c.addURLs(fields[i])
				}
			}
			continue
		}
		if !afterDash && strings.HasPrefix(f, "-") && f != "-" {
			s := f[1:]
			for j := 0; j < len(s); j++ {
				ch := s[j]
				if !('a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z') {
					break
				}
				if strings.IndexByte(kubectlValueShortFlags, ch) >= 0 {
					if j+1 == len(s) && i+1 < len(fields) && fields[i+1] != "--" {
						i++
						c.addURLs(fields[i])
					}
					break
				}
			}
			continue
		}
		posWords = append(posWords, f)
		if !inSetEnv && len(posWords) == 2 && posWords[0] == "set" && posWords[1] == "env" {
			inSetEnv = true
			continue
		}
		if inSetEnv && strings.Contains(f, "=") {
			c.collectLiteralKV(f)
		}
	}
	return c.list()
}

func (c *valCollector) collectLiteralKV(kv string) {
	rawKey, val, ok := strings.Cut(kv, "=")
	if !ok || val == "" {
		return
	}
	c.addURLs(val)
	if val == "true" || val == "false" || val == "null" {
		return
	}
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return
	}
	if HasRoot(key) && !NonSecretBool("k8s_kubectl", key, false) {
		c.add(val)
		return
	}
	segs := strings.FieldsFunc(key, func(r rune) bool { return r == '.' })
	leaf := key
	if len(segs) > 0 {
		leaf = segs[len(segs)-1]
	}
	if NonSecretBool("k8s_kubectl", leaf, false) {
		return
	}
	if PairSecret("k8s_kubectl", leaf, val) {
		c.add(val)
		return
	}
	for _, seg := range segs {
		if HasRoot(seg) && !NonSecretBool("k8s_kubectl", seg, false) {
			c.add(val)
			return
		}
	}
}

// MaskText replaces exact occurrences of secrets in text with RedactedMask,
// matching longer secrets first in a single pass so prefixes do not leave
// tails behind and replacement markers are not re-scanned.
func MaskText(text string, secrets []string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	sorted := slices.Clone(secrets)
	slices.SortFunc(sorted, func(a, b string) int {
		if d := cmp.Compare(len(b), len(a)); d != 0 {
			return d
		}
		return cmp.Compare(a, b)
	})
	pairs := make([]string, 0, len(sorted)*2)
	for _, s := range sorted {
		if s == "" || strings.TrimSpace(s) == "" {
			continue
		}
		pairs = append(pairs, s, RedactedMask)
	}
	if len(pairs) == 0 {
		return text
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

type valCollector struct {
	seen map[string]bool
}

func (c *valCollector) add(s string) {
	if s == "" || strings.TrimSpace(s) == "" {
		return
	}
	c.seen[s] = true
	if trimmed := strings.TrimRight(s, "\r\n"); trimmed != s && strings.TrimSpace(trimmed) != "" {
		c.seen[trimmed] = true
	}
	if strings.Contains(s, "-----BEGIN ") {
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "-----") && len(line) >= 8 {
				c.seen[line] = true
			}
		}
	}
	if q := strconv.Quote(s); len(q) > 2 {
		inner := q[1 : len(q)-1]
		if inner != s && strings.TrimSpace(inner) != "" {
			c.seen[inner] = true
		}
	}
}

func (c *valCollector) addURLs(s string) {
	for _, p := range URLPasswords(s) {
		c.add(p)
	}
}

func (c *valCollector) list() []string {
	if len(c.seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.seen))
	for s := range c.seen {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b string) int {
		if d := cmp.Compare(len(b), len(a)); d != 0 {
			return d
		}
		return cmp.Compare(a, b)
	})
	return out
}

func (c *valCollector) walkYAML(n *yaml.Node, inEnv bool, active map[*yaml.Node]bool) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, ch := range n.Content {
			c.walkYAML(ch, inEnv, active)
		}
	case yaml.AliasNode:
		if n.Alias != nil && !active[n.Alias] {
			active[n.Alias] = true
			c.walkYAML(n.Alias, inEnv, active)
			delete(active, n.Alias)
		}
	case yaml.SequenceNode:
		for _, ch := range n.Content {
			c.walkYAML(ch, false, active)
		}
	case yaml.ScalarNode:
		c.addURLs(n.Value)
		if n.Tag == "!!str" {
			c.walkNestedJSON(n.Value, active)
		}
	case yaml.MappingNode:
		var names []string
		var valNodes []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode, vNode := n.Content[i], n.Content[i+1]
			nk := NormKey(kNode.Value)
			if nk == PairValue {
				valNodes = append(valNodes, vNode)
			} else if slices.Contains(PairNames, nk) && vNode.Kind == yaml.ScalarNode && vNode.Tag != "!!null" {
				names = append(names, vNode.Value)
			}
		}
		for _, vn := range valNodes {
			vs := yamlScalarText(vn)
			if slices.ContainsFunc(names, func(name string) bool { return PairSecret("k8s_helm", name, vs) }) {
				c.collectAllYAML(vn, active)
			}
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode, vNode := n.Content[i], n.Content[i+1]
			k := kNode.Value
			if k == "<<" {
				c.walkYAML(vNode, inEnv, active)
				continue
			}
			holdsObj := yamlHoldsObjects(vNode)
			if (HasRoot(k) && !NonSecretBool("k8s_helm", k, holdsObj)) ||
				(inEnv && PairSecret("k8s_helm", k, yamlScalarText(vNode))) {
				c.collectAllYAML(vNode, active)
				continue
			}
			c.walkYAML(vNode, isEnvKey(k), active)
		}
	}
}

func (c *valCollector) walkNestedJSON(s string, active map[*yaml.Node]bool) {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" || (t[0] != '{' && t[0] != '[') {
		return
	}
	var sub yaml.Node
	if yaml.Unmarshal([]byte(s), &sub) == nil {
		c.walkYAML(&sub, false, active)
	}
}

func (c *valCollector) collectAllYAML(n *yaml.Node, active map[*yaml.Node]bool) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, ch := range n.Content {
			c.collectAllYAML(ch, active)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			c.collectAllYAML(n.Content[i+1], active)
		}
	case yaml.AliasNode:
		if n.Alias != nil && !active[n.Alias] {
			active[n.Alias] = true
			c.collectAllYAML(n.Alias, active)
			delete(active, n.Alias)
		}
	case yaml.ScalarNode:
		c.addURLs(n.Value)
		if n.Tag != "!!bool" && n.Tag != "!!null" {
			c.add(n.Value)
		}
	}
}

func yamlHoldsObjects(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	switch n.Kind {
	case yaml.MappingNode:
		return true
	case yaml.SequenceNode:
		for _, ch := range n.Content {
			target := ch
			if target.Kind == yaml.AliasNode && target.Alias != nil {
				target = target.Alias
			}
			if target.Kind != yaml.MappingNode {
				return false
			}
		}
		return len(n.Content) > 0
	}
	return false
}

func yamlScalarText(n *yaml.Node) any {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n.Kind == yaml.ScalarNode && n.Tag != "!!null" && n.Tag != "!!bool" {
		return n.Value
	}
	if yamlHoldsObjects(n) {
		return map[string]any{}
	}
	return nil
}

func isEnvKey(k string) bool {
	words := KeyWords(k)
	if len(words) == 0 {
		return false
	}
	switch words[len(words)-1] {
	case "env", "envs", "environment":
		return true
	}
	n := NormKey(k)
	return strings.HasSuffix(n, "envvars")
}

// scanBrokenYAML extracts obvious key: value secrets when values is not valid
// YAML (for example, helm fails to parse values.yaml and echoes the line).
func (c *valCollector) scanBrokenYAML(values string) {
	for _, line := range strings.Split(values, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rawKey, rawVal, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.Trim(strings.TrimSpace(rawKey), `"'`)
		val := cleanBrokenYAMLVal(rawVal)
		if key == "" || val == "" || val == "true" || val == "false" || val == "null" || val == "~" {
			continue
		}
		if (HasRoot(key) && !NonSecretBool("k8s_helm", key, false)) || PairSecret("k8s_helm", key, val) {
			c.add(val)
		}
	}
}

func cleanBrokenYAMLVal(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if (s[0] == '"' || s[0] == '\'') && len(s) >= 2 && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

type setGroup struct {
	names []string
	vals  [][]string
}

func (c *valCollector) collectSets(sets []string) {
	groups := map[string]*setGroup{}
	for _, entry := range sets {
		c.addURLs(entry)
		for _, assign := range splitHelmCommas(entry) {
			rawPath, rawVal, hasEq := cutUnescaped(assign, '=')
			if !hasEq {
				continue
			}
			parent, segs := parseHelmPath(strings.TrimSpace(rawPath))
			if len(segs) == 0 {
				continue
			}
			cands := helmValueCandidates(rawVal)
			for _, v := range cands {
				c.addURLs(v)
			}
			leaf := segs[len(segs)-1]
			nk := NormKey(leaf)
			if nk == PairValue || slices.Contains(PairNames, nk) {
				g := groups[parent]
				if g == nil {
					g = &setGroup{}
					groups[parent] = g
				}
				if nk == PairValue {
					g.vals = append(g.vals, cands)
				} else {
					g.names = append(g.names, cands...)
				}
			}
			if NonSecretBool("k8s_helm", leaf, false) {
				continue
			}
			secretSeg := false
			for _, seg := range segs {
				if HasRoot(seg) && !NonSecretBool("k8s_helm", seg, false) {
					secretSeg = true
					break
				}
			}
			if !secretSeg && len(segs) >= 2 {
				for _, anc := range segs[:len(segs)-1] {
					if isEnvKey(anc) && len(cands) > 0 && PairSecret("k8s_helm", leaf, cands[0]) {
						secretSeg = true
						break
					}
				}
			}
			if secretSeg {
				for _, v := range cands {
					if v != "true" && v != "false" && v != "null" {
						c.add(v)
					}
				}
			}
		}
	}
	for _, g := range groups {
		for _, cands := range g.vals {
			sample := ""
			if len(cands) > 0 {
				sample = cands[0]
			}
			if slices.ContainsFunc(g.names, func(name string) bool { return PairSecret("k8s_helm", name, sample) }) {
				for _, v := range cands {
					if v != "true" && v != "false" && v != "null" {
						c.add(v)
					}
				}
			}
		}
	}
}

// splitHelmCommas splits a --set string at unescaped commas outside {...}.
func splitHelmCommas(s string) []string {
	var out []string
	start := 0
	depth := 0
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		switch s[i] {
		case '\\':
			escaped = true
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func cutUnescaped(s string, sep byte) (string, string, bool) {
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == sep {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

// parseHelmPath splits a helm --set path into its parent prefix and unescaped
// segment names (preserving escaped dots like tls\.key inside one segment).
func parseHelmPath(path string) (parent string, segs []string) {
	var rawSegs []string
	var cur strings.Builder
	escaped := false
	bracket := 0
	for i := 0; i < len(path); i++ {
		ch := path[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			cur.WriteByte(ch)
		case '[':
			bracket++
			cur.WriteByte(ch)
		case ']':
			if bracket > 0 {
				bracket--
			}
			cur.WriteByte(ch)
		case '.':
			if bracket == 0 {
				rawSegs = append(rawSegs, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	rawSegs = append(rawSegs, cur.String())
	if len(rawSegs) > 1 {
		parent = strings.Join(rawSegs[:len(rawSegs)-1], ".")
	}
	for _, rs := range rawSegs {
		// Strip trailing array subscripts like users[0] -> users; if a segment
		// starts with [0], skip its subscript and keep any remainder.
		base := rs
		if idx := strings.IndexByte(base, '['); idx >= 0 {
			base = base[:idx]
		}
		base = unescapeHelm(base)
		if base != "" {
			segs = append(segs, base)
		}
	}
	return parent, segs
}

func helmValueCandidates(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		inner := trimmed[1 : len(trimmed)-1]
		var out []string
		for _, elem := range splitHelmCommas(inner) {
			u := unescapeHelm(strings.TrimSpace(elem))
			if u != "" {
				out = append(out, u)
			}
			if e := strings.TrimSpace(elem); e != "" && e != u {
				out = append(out, e)
			}
		}
		return out
	}
	u := unescapeHelm(raw)
	if raw != u && raw != "" {
		return []string{u, raw}
	}
	if u != "" {
		return []string{u}
	}
	return nil
}

func unescapeHelm(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			b.WriteByte(s[i])
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		b.WriteByte(s[i])
	}
	if escaped {
		b.WriteByte('\\')
	}
	return b.String()
}
