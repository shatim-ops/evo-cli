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
	"unicode"

	"gopkg.in/yaml.v3"
)

// RedactedMask replaces exact occurrences of secret values passed to helm or
// kubectl when those values appear in the command's output (#2465).
const RedactedMask = "[redacted]"

// HelmValues extracts secret scalar values and URL userinfo passwords from
// k8s_helm's values YAML, --set overrides and URLs such as repo_url and chart
// (#2465). It shares the credential-key rules with HTTP result redaction
// (Fields, NonSecretFields, PairSecret) and additionally extracts the password
// part of any scheme://[user]:pass@host URL under any key.
func HelmValues(values string, sets []string, urls ...string) []string {
	vals, _, _ := helmValuesWithStats(values, sets, urls...)
	return vals
}

func helmValuesWithStats(values string, sets []string, urls ...string) ([]string, int, int) {
	c := newValCollector()
	for _, u := range urls {
		c.addURLs(u)
	}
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
			c.walkYAML(&doc, false)
		}
		if broken {
			c.scanBrokenYAML(values)
		}
	}
	c.collectSets(sets)
	return c.list(), c.holdsObjSteps, c.mergeSeqSteps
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

// knownKubectlVerbs are kubectl's built-in commands: an unknown first
// positional word is collected as a candidate secret so child kubectl cannot
// echo it back if executed.
var knownKubectlVerbs = map[string]bool{
	"get": true, "describe": true, "logs": true, "log": true, "top": true,
	"version": true, "api-resources": true, "api-versions": true, "explain": true,
	"events": true, "cluster-info": true, "config": true, "auth": true,
	"rollout": true, "diff": true, "wait": true,
	"create": true, "expose": true, "run": true, "set": true, "delete": true,
	"scale": true, "autoscale": true, "certificate": true, "cordon": true,
	"uncordon": true, "drain": true, "taint": true, "exec": true, "debug": true,
	"apply": true, "patch": true, "replace": true, "label": true, "annotate": true,
	"edit": true, "cp": true, "port-forward": true, "proxy": true, "attach": true,
	"kustomize": true, "completion": true, "plugin": true,
}

var benignOutputFormats = map[string]bool{
	"json": true, "yaml": true, "wide": true, "name": true, "kyaml": true,
	"plaintext": true, "plaintext-openapiv2": true,
	"template": true, "go-template": true, "templatefile": true, "go-template-file": true,
	"jsonpath": true, "jsonpath-as-json": true, "jsonpath-file": true,
	"custom-columns": true, "custom-columns-file": true,
}

// KubectlValues extracts secret scalar values and URL userinfo passwords from
// kubectl arguments (--from-literal, --env, --set, --set-string,
// --docker-password, "set env" after any flags, URLs with userinfo, and
// unknown command words or custom -o expressions).
// Unlike HelmValues, kubectl arguments do not split values on commas or braces:
// everything after the first '=' is taken whole (#2465).
func KubectlValues(fields []string) []string {
	c := newValCollector()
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
			case "output":
				if !hasVal && i+1 < len(fields) && fields[i+1] != "--" {
					i++
					val = fields[i]
					c.addURLs(val)
				}
				c.collectOutputVal(val)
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
					var val string
					if j+1 < len(s) {
						val = strings.TrimPrefix(s[j+1:], "=")
					} else if i+1 < len(fields) && fields[i+1] != "--" {
						i++
						val = fields[i]
						c.addURLs(val)
					}
					if ch == 'o' {
						c.collectOutputVal(val)
					}
					break
				}
			}
			continue
		}
		posWords = append(posWords, f)
		if len(posWords) == 1 && !knownKubectlVerbs[f] {
			c.add(f)
		}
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

func (c *valCollector) collectOutputVal(val string) {
	v := strings.TrimSpace(val)
	if v == "" || benignOutputFormats[strings.ToLower(v)] {
		return
	}
	if _, expr, ok := strings.Cut(v, "="); ok {
		if expr != "" {
			c.add(expr)
		}
		c.add(v)
		return
	}
	if !knownKubectlVerbs[strings.ToLower(v)] {
		c.add(v)
	}
}

// CleanKubectlArgs returns raw with secret-bearing flags, literals and
// userinfo URLs omitted so stopped_at_limit next_args never echoes sensitive
// inputs back.
func CleanKubectlArgs(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	var kept []string
	var posWords []string
	inSetEnv := false
	afterDash := false
	hasLiteralSecret := func(kv string) bool {
		probe := newValCollector()
		probe.collectLiteralKV(kv)
		return len(probe.seen) > 0
	}
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if !afterDash && f == "--" {
			afterDash = true
			kept = append(kept, f)
			continue
		}
		if !afterDash && strings.HasPrefix(f, "--") {
			name, val, hasVal := strings.Cut(strings.TrimLeft(f, "-"), "=")
			name = strings.ReplaceAll(name, "_", "-")
			switch name {
			case "docker-password":
				if !hasVal && i+1 < len(fields) && fields[i+1] != "--" {
					i++
				}
				continue
			case "from-literal", "env", "set", "set-string":
				if hasVal {
					if hasLiteralSecret(val) || len(URLPasswords(f)) > 0 {
						continue
					}
					kept = append(kept, f)
					continue
				}
				if i+1 < len(fields) && fields[i+1] != "--" {
					next := fields[i+1]
					i++
					if hasLiteralSecret(next) || len(URLPasswords(next)) > 0 {
						continue
					}
					kept = append(kept, f, next)
					continue
				}
				kept = append(kept, f)
				continue
			default:
				if !hasVal && kubectlValueLongFlags[name] && i+1 < len(fields) && fields[i+1] != "--" {
					next := fields[i+1]
					i++
					if len(URLPasswords(f)) > 0 || len(URLPasswords(next)) > 0 {
						continue
					}
					kept = append(kept, f, next)
					continue
				}
				if len(URLPasswords(f)) > 0 {
					continue
				}
				kept = append(kept, f)
				continue
			}
		}
		if !afterDash && strings.HasPrefix(f, "-") && f != "-" {
			s := f[1:]
			consumedNext := false
			drop := len(URLPasswords(f)) > 0
			var next string
			for j := 0; j < len(s); j++ {
				ch := s[j]
				if !('a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z') {
					break
				}
				if strings.IndexByte(kubectlValueShortFlags, ch) >= 0 {
					if j+1 == len(s) && i+1 < len(fields) && fields[i+1] != "--" {
						i++
						next = fields[i]
						consumedNext = true
						if len(URLPasswords(next)) > 0 {
							drop = true
						}
					}
					break
				}
			}
			if drop {
				continue
			}
			kept = append(kept, f)
			if consumedNext {
				kept = append(kept, next)
			}
			continue
		}
		posWords = append(posWords, f)
		if !inSetEnv && len(posWords) == 2 && posWords[0] == "set" && posWords[1] == "env" {
			inSetEnv = true
			kept = append(kept, f)
			continue
		}
		if inSetEnv && strings.Contains(f, "=") && hasLiteralSecret(f) {
			continue
		}
		if len(URLPasswords(f)) > 0 {
			continue
		}
		kept = append(kept, f)
	}
	masked := KubectlValues(fields)
	if len(masked) > 0 {
		filtered := kept[:0]
		for _, tok := range kept {
			if MaskText(tok, masked) == tok {
				filtered = append(filtered, tok)
			}
		}
		kept = filtered
	}
	return strings.Join(kept, " ")
}

func (c *valCollector) collectLiteralKV(kv string) {
	rawKey, val, ok := strings.Cut(kv, "=")
	if !ok || val == "" {
		return
	}
	c.addURLs(val)
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return
	}
	segs := strings.FieldsFunc(key, func(r rune) bool { return r == '.' })
	leaf := key
	if len(segs) > 0 {
		leaf = segs[len(segs)-1]
	}
	if NonSecretBool("k8s_kubectl", leaf, false) || NonSecretBool("k8s_kubectl", key, false) {
		return
	}
	if kubeSecretKey("k8s_kubectl", key, false) || kubeSecretKey("k8s_kubectl", leaf, false) || PairSecret("k8s_kubectl", leaf, val) {
		c.add(val)
		return
	}
	for _, seg := range segs {
		if HasRoot(seg) && !NonSecretBool("k8s_kubectl", seg, true) {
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

type walkKey struct {
	node  *yaml.Node
	inEnv bool
}

type yamlPairInfo struct {
	byKey    map[string][]*yaml.Node
	names    []string
	valNodes []*yaml.Node
}

type valCollector struct {
	seen          map[string]bool
	walked        map[walkKey]bool
	walkedMerge   map[walkKey]bool
	collected     map[*yaml.Node]bool
	holdsObj      map[*yaml.Node]bool
	pairInfo      map[*yaml.Node]*yamlPairInfo
	seenJSON      map[string]bool
	holdsObjSteps int
	mergeSeqSteps int
}

func newValCollector() valCollector {
	return valCollector{
		seen:        map[string]bool{},
		walked:      map[walkKey]bool{},
		walkedMerge: map[walkKey]bool{},
		collected:   map[*yaml.Node]bool{},
		holdsObj:    map[*yaml.Node]bool{},
		pairInfo:    map[*yaml.Node]*yamlPairInfo{},
		seenJSON:    map[string]bool{},
	}
}

func isSecretLine(line string) bool {
	if len(line) < 4 || strings.HasPrefix(line, "-----") {
		return false
	}
	return strings.ContainsFunc(line, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	})
}

func (c *valCollector) add(s string) {
	if s == "" || strings.TrimSpace(s) == "" {
		return
	}
	c.seen[s] = true
	if trimmed := strings.TrimRight(s, "\r\n"); trimmed != s && strings.TrimSpace(trimmed) != "" {
		c.seen[trimmed] = true
	}
	if strings.Contains(s, "\n") {
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			if isSecretLine(line) {
				c.seen[line] = true
				if q := strconv.Quote(line); len(q) > 2 {
					if inner := q[1 : len(q)-1]; inner != line && strings.TrimSpace(inner) != "" {
						c.seen[inner] = true
					}
				}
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

func isYAMLMergeKey(kNode *yaml.Node) bool {
	return kNode != nil && kNode.Kind == yaml.ScalarNode && kNode.Tag == "!!merge" && kNode.Value == "<<"
}

func (c *valCollector) walkMergeTarget(vNode *yaml.Node, inEnv bool) {
	target := derefYAML(vNode)
	if target == nil {
		return
	}
	wk := walkKey{node: target, inEnv: inEnv}
	if c.walkedMerge[wk] {
		return
	}
	c.walkedMerge[wk] = true
	if target.Kind == yaml.SequenceNode {
		for _, ch := range target.Content {
			c.mergeSeqSteps++
			c.walkYAML(ch, inEnv)
		}
		return
	}
	c.walkYAML(target, inEnv)
}
func derefYAML(n *yaml.Node) *yaml.Node {
	seen := map[*yaml.Node]bool{}
	for n != nil && n.Kind == yaml.AliasNode && n.Alias != nil && !seen[n] {
		seen[n] = true
		n = n.Alias
	}
	return n
}

func (c *valCollector) walkYAML(n *yaml.Node, inEnv bool) {
	if n == nil {
		return
	}
	wk := walkKey{node: n, inEnv: inEnv}
	if c.walked[wk] {
		return
	}
	c.walked[wk] = true
	switch n.Kind {
	case yaml.DocumentNode:
		for _, ch := range n.Content {
			c.walkYAML(ch, inEnv)
		}
	case yaml.AliasNode:
		if target := derefYAML(n); target != nil && target != n {
			c.walkYAML(target, inEnv)
		}
	case yaml.SequenceNode:
		for _, ch := range n.Content {
			c.walkYAML(ch, false)
		}
	case yaml.ScalarNode:
		c.addURLs(n.Value)
		if n.Tag == "!!str" {
			c.walkNestedJSON(n.Value)
		}
	case yaml.MappingNode:
		pi := c.getPairInfo(n)
		for _, vn := range pi.valNodes {
			vs := c.yamlScalarText(vn)
			if slices.ContainsFunc(pi.names, func(name string) bool { return PairSecret("k8s_helm", name, vs) }) {
				c.collectAllYAML(vn)
			}
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode := derefYAML(n.Content[i])
			vNode := n.Content[i+1]
			if kNode == nil {
				continue
			}
			k := kNode.Value
			if isYAMLMergeKey(kNode) {
				c.walkMergeTarget(vNode, inEnv)
				continue
			}
			holdsObj := c.yamlHoldsObjects(vNode)
			if kubeSecretKey("k8s_helm", k, holdsObj) ||
				(inEnv && !holdsObj && PairSecret("k8s_helm", k, c.yamlScalarText(vNode))) {
				c.collectAllYAML(vNode)
				continue
			}
			c.walkYAML(vNode, isEnvKey(k))
		}
	}
}

func (c *valCollector) getPairInfo(n *yaml.Node) *yamlPairInfo {
	n = derefYAML(n)
	if n == nil || (n.Kind != yaml.MappingNode && n.Kind != yaml.SequenceNode) {
		return &yamlPairInfo{}
	}
	if pi, ok := c.pairInfo[n]; ok {
		return pi
	}
	pi := &yamlPairInfo{byKey: map[string][]*yaml.Node{}}
	c.pairInfo[n] = pi // cycle guard

	localSeen := map[string]bool{}
	mergeFrom := func(m *yaml.Node) {
		m = derefYAML(m)
		if m == nil || (m.Kind != yaml.MappingNode && m.Kind != yaml.SequenceNode) {
			return
		}
		child := c.getPairInfo(m)
		for kName, nodes := range child.byKey {
			if !localSeen[kName] {
				localSeen[kName] = true
				pi.byKey[kName] = append(pi.byKey[kName], nodes...)
			}
		}
	}
	if n.Kind == yaml.SequenceNode {
		for _, ch := range n.Content {
			c.mergeSeqSteps++
			mergeFrom(ch)
		}
		return pi
	}

	for i := 0; i+1 < len(n.Content); i += 2 {
		kNode := derefYAML(n.Content[i])
		vNode := derefYAML(n.Content[i+1])
		if kNode == nil || vNode == nil || isYAMLMergeKey(kNode) {
			continue
		}
		localSeen[kNode.Value] = true
		nk := NormKey(kNode.Value)
		if nk == PairValue || slices.Contains(PairNames, nk) {
			pi.byKey[kNode.Value] = append(pi.byKey[kNode.Value], vNode)
		}
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		kNode := derefYAML(n.Content[i])
		if !isYAMLMergeKey(kNode) {
			continue
		}
		mergeFrom(n.Content[i+1])
	}
	for kName, nodes := range pi.byKey {
		nk := NormKey(kName)
		if nk == PairValue {
			pi.valNodes = append(pi.valNodes, nodes...)
		} else if slices.Contains(PairNames, nk) {
			for _, vn := range nodes {
				if vn.Kind == yaml.ScalarNode && vn.Tag != "!!null" {
					pi.names = append(pi.names, vn.Value)
				}
			}
		}
	}
	return pi
}

func (c *valCollector) walkNestedJSON(s string) {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" || (t[0] != '{' && t[0] != '[') || c.seenJSON[s] {
		return
	}
	c.seenJSON[s] = true
	var sub yaml.Node
	if yaml.Unmarshal([]byte(s), &sub) == nil {
		c.walkYAML(&sub, false)
	}
}

func (c *valCollector) collectAllYAML(n *yaml.Node) {
	if n == nil || c.collected[n] {
		return
	}
	c.collected[n] = true
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, ch := range n.Content {
			c.collectAllYAML(ch)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode := derefYAML(n.Content[i])
			vNode := n.Content[i+1]
			if kNode != nil {
				k := kNode.Value
				if NonSecretBool("k8s_helm", k, c.yamlHoldsObjects(vNode)) {
					continue
				}
				ws := KeyWords(k)
				if len(ws) >= 2 && ws[len(ws)-2] == "public" && (ws[len(ws)-1] == "key" || ws[len(ws)-1] == "keys") {
					continue
				}
			}
			c.collectAllYAML(vNode)
		}
	case yaml.AliasNode:
		if target := derefYAML(n); target != nil && target != n {
			c.collectAllYAML(target)
		}
	case yaml.ScalarNode:
		c.addURLs(n.Value)
		if n.Tag != "!!bool" && n.Tag != "!!null" {
			c.add(n.Value)
		}
	}
}

func (c *valCollector) yamlHoldsObjects(n *yaml.Node) bool {
	n = derefYAML(n)
	if n == nil {
		return false
	}
	if res, ok := c.holdsObj[n]; ok {
		return res
	}
	c.holdsObj[n] = false // cycle guard
	res := false
	switch n.Kind {
	case yaml.MappingNode:
		res = true
	case yaml.SequenceNode:
		res = len(n.Content) > 0
		for _, ch := range n.Content {
			c.holdsObjSteps++
			target := derefYAML(ch)
			if target == nil || target.Kind != yaml.MappingNode {
				res = false
				break
			}
		}
	}
	c.holdsObj[n] = res
	return res
}

func (c *valCollector) yamlScalarText(n *yaml.Node) any {
	n = derefYAML(n)
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode && n.Tag != "!!null" && n.Tag != "!!bool" {
		return n.Value
	}
	if c.yamlHoldsObjects(n) {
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

var kubeSecretTailWords = []string{
	"token", "tokens", "pass", "passes", "pwd", "pwds",
	"credential", "credentials", "key", "keys",
	"apikey", "apikeys", "passphrase", "passphrases",
}

// kubeSecretKey reports whether key k in helm values/set or kubectl arguments
// names a credential (covering snake_case, camelCase and kebab-case variants
// like api_token, apiToken, api-token, auth_token, db_password, client_secret,
// signing_key, while respecting NonSecretFields, public_key and bare 'key').
func kubeSecretKey(tool, k string, holdsObj bool) bool {
	if NonSecretBool(tool, k, holdsObj) {
		return false
	}
	if HasRoot(k) {
		return true
	}
	if holdsObj {
		return false
	}
	words := KeyWords(k)
	for len(words) > 1 && isAllDigits(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	last := strings.TrimRight(words[len(words)-1], "0123456789")
	if !slices.Contains(kubeSecretTailWords, last) {
		return false
	}
	if (last == "key" || last == "keys") && len(words) < 2 {
		return false
	}
	if len(words) >= 2 {
		prev := words[len(words)-2]
		if prev == "public" {
			return false
		}
		if last == "tokens" && slices.Contains(nonSecretTokenPrefixes, prev) {
			return false
		}
	}
	return true
}

type brokenPairState struct {
	names []string
	vals  [][]string
}

// scanBrokenYAML extracts secrets when values is not valid YAML (single-line
// scalars, name/value pairs, and indented '|' / '>' block scalars).
func (c *valCollector) scanBrokenYAML(values string) {
	lines := strings.Split(values, "\n")
	states := map[int]*brokenPairState{}
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		trimmedLeft := strings.TrimLeft(line, " \t")
		if trimmedLeft == "" || strings.HasPrefix(trimmedLeft, "#") {
			continue
		}
		baseIndent := len(line) - len(trimmedLeft)
		keyCol := baseIndent
		hasDash := false
		body := trimmedLeft
		if body == "-" || strings.HasPrefix(body, "- ") || strings.HasPrefix(body, "-\t") {
			hasDash = true
			for col := range states {
				if col >= baseIndent {
					delete(states, col)
				}
			}
			rest := strings.TrimLeft(body[1:], " \t")
			if rest == "" || strings.HasPrefix(rest, "#") {
				continue
			}
			keyCol = len(line) - len(rest)
			body = rest
		} else {
			for col := range states {
				if col > keyCol {
					delete(states, col)
				}
			}
		}
		rawKey, rawVal, ok := strings.Cut(body, ":")
		if !ok {
			continue
		}
		key := strings.Trim(strings.TrimSpace(rawKey), `"'`)
		if key == "" {
			continue
		}
		val, quoted := cleanBrokenYAMLVal(rawVal)
		nk := NormKey(key)
		var cands []string
		if !quoted {
			if folded, isBlock := parseBlockScalarHeader(val); isBlock {
				minIndent := keyCol + 1
				if hasDash {
					minIndent = baseIndent + 1
				}
				firstContentIndent := -1
				var blockLines []string
				for i+1 < len(lines) {
					nextLine := strings.TrimRight(lines[i+1], "\r")
					nextTrim := strings.TrimLeft(nextLine, " \t")
					if nextTrim == "" {
						blockLines = append(blockLines, "")
						i++
						continue
					}
					nextIndent := len(nextLine) - len(nextTrim)
					if nextIndent < minIndent {
						break
					}
					if hasDash && nextIndent <= keyCol {
						if nextTrim == "-" || strings.HasPrefix(nextTrim, "- ") || strings.HasPrefix(nextTrim, "-\t") {
							break
						}
						if nk == PairValue && looksLikePairNameLine(nextTrim) {
							break
						}
						if firstContentIndent < 0 && looksLikeBrokenYAMLKeyLine(nextTrim) {
							break
						}
					}
					if firstContentIndent < 0 {
						firstContentIndent = nextIndent
						if firstContentIndent > keyCol {
							minIndent = keyCol + 1
						}
					}
					blockLines = append(blockLines, nextLine)
					i++
				}
				cands = blockScalarCandidates(blockLines, folded)
			} else if val != "" && !isUnquotedYAMLBoolOrNull(val) {
				cands = []string{val}
			}
		} else if val != "" {
			cands = []string{val}
		}
		if len(cands) == 0 {
			continue
		}
		for _, cv := range cands {
			c.addURLs(cv)
		}
		if nk == PairValue || slices.Contains(PairNames, nk) {
			st := states[keyCol]
			if st == nil {
				st = &brokenPairState{}
				states[keyCol] = st
			}
			if nk == PairValue {
				st.vals = append(st.vals, cands)
				sample := cands[0]
				if slices.ContainsFunc(st.names, func(n string) bool { return PairSecret("k8s_helm", n, sample) }) {
					for _, cv := range cands {
						c.add(cv)
					}
				}
			} else {
				st.names = append(st.names, cands[0])
				for _, prev := range st.vals {
					if len(prev) > 0 && PairSecret("k8s_helm", cands[0], prev[0]) {
						for _, cv := range prev {
							c.add(cv)
						}
					}
				}
			}
		}
		if kubeSecretKey("k8s_helm", key, false) {
			for _, cv := range cands {
				c.add(cv)
			}
		}
	}
}

func looksLikePairNameLine(trimmed string) bool {
	rk, rv, ok := strings.Cut(trimmed, ":")
	if !ok || (rv != "" && rv[0] != ' ' && rv[0] != '\t') {
		return false
	}
	k := strings.Trim(strings.TrimSpace(rk), `"'`)
	return slices.Contains(PairNames, NormKey(k))
}

func looksLikeBrokenYAMLKeyLine(trimmed string) bool {
	rk, rv, ok := strings.Cut(trimmed, ":")
	if !ok || (rv != "" && rv[0] != ' ' && rv[0] != '\t') {
		return false
	}
	k := strings.Trim(strings.TrimSpace(rk), `"'`)
	if k == "" {
		return false
	}
	for _, r := range k {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func parseBlockScalarHeader(val string) (folded bool, ok bool) {
	if val == "" || (val[0] != '|' && val[0] != '>') {
		return false, false
	}
	for i := 1; i < len(val); i++ {
		ch := val[i]
		if ch != '+' && ch != '-' && (ch < '1' || ch > '9') {
			return false, false
		}
	}
	return val[0] == '>', true
}

func blockScalarCandidates(rawLines []string, folded bool) []string {
	minIndent := -1
	for _, l := range rawLines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " \t"))
		if minIndent < 0 || ind < minIndent {
			minIndent = ind
		}
	}
	if minIndent < 0 {
		return nil
	}
	dedented := make([]string, 0, len(rawLines))
	var nonEmpty []string
	for _, l := range rawLines {
		if strings.TrimSpace(l) == "" {
			dedented = append(dedented, "")
			continue
		}
		d := l[minIndent:]
		dedented = append(dedented, d)
		nonEmpty = append(nonEmpty, strings.TrimSpace(d))
	}
	joined := strings.TrimRight(strings.Join(dedented, "\n"), "\n")
	var out []string
	if joined != "" {
		out = append(out, joined)
	}
	if folded && len(nonEmpty) > 1 {
		out = append(out, strings.Join(nonEmpty, " "))
	}
	for _, line := range nonEmpty {
		if isSecretLine(line) {
			out = append(out, line)
		}
	}
	return out
}

func isUnquotedYAMLBoolOrNull(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "null", "~":
		return true
	}
	return false
}

func cleanBrokenYAMLVal(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if s[0] == '"' {
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			ch := s[i]
			if escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '\\', '"':
					b.WriteByte(ch)
				default:
					b.WriteByte('\\')
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				rem := strings.TrimSpace(s[i+1:])
				if rem == "" || strings.HasPrefix(rem, "#") {
					return b.String(), true
				}
				break
			}
			b.WriteByte(ch)
		}
	} else if s[0] == '\'' {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				rem := strings.TrimSpace(s[i+1:])
				if rem == "" || strings.HasPrefix(rem, "#") {
					return b.String(), true
				}
				break
			}
			b.WriteByte(s[i])
		}
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s, false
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
			secretSeg := kubeSecretKey("k8s_helm", leaf, false)
			if !secretSeg {
				for _, seg := range segs[:len(segs)-1] {
					if HasRoot(seg) && !NonSecretBool("k8s_helm", seg, true) {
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

// CleanHelmSets removes secret-bearing --set assignments (including secret
// value elements of pairs split across multiple --set entries and URLs with
// userinfo) while preserving safe --set entries.
func CleanHelmSets(sets []string) (kept []string, stripped bool) {
	if len(sets) == 0 {
		return nil, false
	}
	groups := map[string]*setGroup{}
	for _, entry := range sets {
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
		}
	}
	isSecretAssign := func(assign string) bool {
		if HasURLUserinfo(assign) || len(URLPasswords(assign)) > 0 {
			return true
		}
		rawPath, rawVal, hasEq := cutUnescaped(assign, '=')
		if !hasEq {
			return false
		}
		parent, segs := parseHelmPath(strings.TrimSpace(rawPath))
		if len(segs) == 0 {
			return false
		}
		cands := helmValueCandidates(rawVal)
		for _, v := range cands {
			if HasURLUserinfo(v) || len(URLPasswords(v)) > 0 {
				return true
			}
		}
		leaf := segs[len(segs)-1]
		nk := NormKey(leaf)
		if !NonSecretBool("k8s_helm", leaf, false) {
			secretSeg := kubeSecretKey("k8s_helm", leaf, false)
			if !secretSeg {
				for _, seg := range segs[:len(segs)-1] {
					if HasRoot(seg) && !NonSecretBool("k8s_helm", seg, true) {
						secretSeg = true
						break
					}
				}
			}
			if secretSeg && strings.TrimSpace(rawVal) != "" {
				return true
			}
		}
		if nk == PairValue && strings.TrimSpace(rawVal) != "" {
			sample := ""
			if len(cands) > 0 {
				sample = cands[0]
			}
			if g := groups[parent]; g != nil {
				if slices.ContainsFunc(g.names, func(name string) bool { return PairSecret("k8s_helm", name, sample) }) {
					return true
				}
			}
		}
		return false
	}
	for _, entry := range sets {
		assigns := splitHelmCommas(entry)
		if len(assigns) == 1 {
			if isSecretAssign(assigns[0]) {
				stripped = true
				continue
			}
			kept = append(kept, entry)
			continue
		}
		var subKept []string
		for _, a := range assigns {
			if isSecretAssign(a) {
				stripped = true
				continue
			}
			subKept = append(subKept, a)
		}
		if len(subKept) > 0 {
			kept = append(kept, strings.Join(subKept, ","))
		}
	}
	return kept, stripped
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
		out := []string{trimmed}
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
