// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// Completion of argument values by Tab (release plan 1.5, dogfood 28.10):
// an argument that names a resource of the project or an entry of a
// catalogue is completed from the read tool that lists them. One place
// decides which list completes which argument (completionOf): Decl.Completes
// of the tool, valueRefs by the argument's name (a name or an id of the
// list), then the kinds of Decl.IDArgs by their listTool, with a tool's
// exceptions in Decl.NoCompletion. The CLI asks Complete for every
// command alike. Nothing here writes, asks for consent or goes to the
// journal; a secret's value is never listed.

// completion is the list an argument's values come from.
type completion struct {
	// list is a read tool that takes no required argument.
	list string
	// field is the item's field that is the value ("id", "name", "path");
	// the item's name, when the value is another field, describes it.
	field string
	// byName: the argument takes a name as well as an id (vm_get, D:
	// ownerKind.byName), so names are offered too.
	byName bool
	// foldName: secondary names match case-insensitively (strings.EqualFold)
	// when filtering ambiguous candidates (e.g. subnets and images).
	foldName bool
}

// valueRefs complete an argument by its name, in every tool that has it,
// unless Decl.NoCompletion makes an exception; the rest of the ids come from
// the kinds of Decl.IDArgs.
var valueRefs = map[string]completion{
	"region":               {list: "list_zones", field: "name"},
	"zone":                 {list: "list_zones", field: "name"},
	"availability_zone_id": {list: "list_zones", field: "id"},
	"flavor":               {list: "list_flavors", field: "name"},
	"image":                {list: "image_list", field: "name"},
	"image_id":             {list: "image_list", field: "id", foldName: true},
	"bucket":               {list: "s3_buckets", field: "name"},
	"path":                 {list: "secret_list", field: "path"},
	"project_id":           {list: "org_projects", field: "id"},
	"vm_id":                {list: "vm_list", field: "id", byName: true},
	"subnet_id":            {list: "list_subnets", field: "id", foldName: true},
	"vpc_id":               {list: "vpc_list", field: "id"},
	"disk_id":              {list: "disk_list", field: "id"},
	"security_group_id":    {list: "list_security_groups", field: "id"},
}

// completionOf is how (tool, arg) is completed, if it is; an argument of
// Decl.RefArgs takes a name (D57), so names are offered too. An argument
// whose schema declares a strict format (such as format:uuid) never inserts
// resource names as values: only the formatted value is offered, with the
// resource name kept in Candidate.Note.
func (r *Registry) completionOf(tool, arg string) (completion, bool) {
	t, ok := r.Lookup(tool)
	// The empty name is for root flags. An external tool must never
	// inherit a cloud list, even via an explicit completion or ID kind.
	if (!ok && tool != "") || t.Decl.External {
		return completion{}, false
	}
	c, ok := r.completionDeclared(t.Decl, arg)
	if !ok {
		return completion{}, false
	}
	if t.Decl.takesName(arg) {
		c.byName = true
		c.foldName = true
	}
	if r.argHasFormat(tool, arg) {
		c.byName = false
	}
	return c, true
}

// argHasFormat reports whether (tool, arg) declares a schema format
// enforced by CheckArgs (such as uuid, cidr, plan-id, or stack-job-id).
func (r *Registry) argHasFormat(tool, arg string) bool {
	t, ok := r.Lookup(tool)
	if !ok {
		return false
	}
	props, _ := t.InputSchema["properties"].(map[string]any)
	p, _ := props[arg].(map[string]any)
	f, _ := p["format"].(string)
	return f != ""
}

func (r *Registry) completionDeclared(d Decl, arg string) (completion, bool) {
	if _, no := d.NoCompletion[arg]; no {
		return completion{}, false
	}
	// The tool's own declaration decides: its list or none, never the
	// list valueRefs has for the same name in another product.
	if c, ok := d.Completes[arg]; ok {
		c.foldName = c.foldName || c.byName
		return c, r.listable(c.list)
	}
	if c, ok := valueRefs[arg]; ok && r.listable(c.list) {
		return c, true
	}
	for _, a := range d.IDArgs {
		if a.name == arg && a.kind != nil && a.kind.listTool != "" && r.listable(a.kind.listTool) {
			return completion{list: a.kind.listTool, field: "id", byName: a.kind.byName}, true
		}
	}
	return completion{}, false
}

// listable: the tool is a read the registry has, with no required argument.
func (r *Registry) listable(name string) bool {
	t, ok := r.Lookup(name)
	if !ok || t.Decl.External || t.Mutating || IsSensitive(t) {
		return false
	}
	req, _ := t.InputSchema["required"].([]string)
	return len(req) == 0
}

// Completes reports whether Complete has values for (tool, arg).
func (r *Registry) Completes(tool, arg string) bool {
	_, ok := r.completionOf(tool, arg)
	return ok
}

// CompletionTimeout bounds a Tab: an empty answer beats a shell that hangs.
var CompletionTimeout = 1500 * time.Millisecond

// completionTTL is how long the values of a list are kept: Tab after Tab
// asks the cloud once.
const completionTTL = 3 * time.Minute

// Candidate is a value Tab offers and what it is (a name beside an id).
type Candidate struct {
	Value, Note string
}

// Complete is the values of (tool, arg) that start with prefix (case
// insensitive), from its list (completionOf): the cache of the last
// minutes, else one read bounded by CompletionTimeout. Without a key or a
// project, or on any error, there are none — Tab stays silent.
func (r *Registry) Complete(ctx context.Context, tool, arg, prefix string) []Candidate {
	c, ok := r.completionOf(tool, arg)
	if !ok {
		return nil
	}
	return r.completeWith(ctx, tool, arg, c, prefix)
}

// CompleteAny completes a CLI positional slot that routes values across
// multiple tool arguments (such as "vm_id|name" or "subnet_id|name"): when
// a single argument is given it delegates to Complete; when two arguments
// are given where the first completes IDs and the second is an unformatted
// name argument, both IDs (with name notes) and names (with ID notes) are
// offered.
func (r *Registry) CompleteAny(ctx context.Context, tool string, args []string, prefix string) []Candidate {
	if len(args) == 0 {
		return nil
	}
	if len(args) == 1 {
		return r.Complete(ctx, tool, args[0], prefix)
	}
	c, ok := r.completionOf(tool, args[0])
	if !ok {
		for _, name := range args[1:] {
			if r.Completes(tool, name) {
				return r.Complete(ctx, tool, name, prefix)
			}
		}
		return nil
	}
	if c.field != "name" && !r.argHasFormat(tool, args[1]) {
		c.byName = true
	}
	return r.completeWith(ctx, tool, args[0], c, prefix)
}

func (r *Registry) completeWith(ctx context.Context, tool, arg string, c completion, prefix string) []Candidate {
	eng, err := r.newEngine(nil)
	if err != nil || eng.Config.KeyID == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(c.list + "\x00" + eng.Config.ProjectID + "\x00" + eng.Config.KeyID))
	path := ""
	if dir := config.CacheDir(); dir != "" {
		path = filepath.Join(dir, "completion", hex.EncodeToString(sum[:12])+".json")
	}
	items, fresh := readCompletionCache(path)
	if !fresh {
		ctx, cancel := context.WithTimeout(stepOf(ctx), CompletionTimeout)
		defer cancel()
		text, isErr := r.unchecked[c.list](ctx, map[string]any{})
		if isErr {
			return nil
		}
		items = completionItems(text, c.field)
		writeCompletionCache(path, items)
	}
	primaryVals := make(map[string]bool, len(items))
	var nameCounts map[string]int
	foldName := completionNameFold(tool, arg, c)
	nameKey := func(name string) string {
		if foldName {
			return equalFoldKey(name)
		}
		return name
	}
	if c.byName && c.field != "name" {
		nameCounts = make(map[string]int, len(items))
	}
	for _, it := range items {
		if v := it[c.field]; v != "" {
			primaryVals[equalFoldKey(v)] = true
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				primaryVals[equalFoldKey(trimmed)] = true
			}
		}
		if nameCounts != nil {
			if name := it["name"]; name != "" {
				nameCounts[nameKey(name)]++
			}
		}
	}
	var out []Candidate
	low := equalFoldKey(prefix)
	add := func(v, note string) {
		// Never mutate Candidate.Value: rewriting control/tab/separator
		// characters or letting Cobra trim leading/trailing whitespace
		// would change the inserted shell argument and could collide with
		// or select a different resource. Skip unsafe values (ID-backed
		// resources remain completable by their safe ID) and sanitize only
		// the human-readable Note.
		if v == "" || strings.TrimSpace(v) != v || output.SanitizeCell(v) != v {
			return
		}
		note = strings.TrimSpace(output.SanitizeCell(note))
		if strings.HasPrefix(equalFoldKey(v), low) {
			out = append(out, Candidate{Value: v, Note: note})
		}
	}
	for _, it := range items {
		v := it[c.field]
		note := it["name"]
		if c.field == "name" {
			note = ""
		}
		if !r.primaryCandidateRefused(tool, arg, v) {
			add(v, note)
		}
		if c.byName && c.field != "name" {
			name := it["name"]
			// Omit secondary name candidates that collide with any item's
			// primary value (where ID matching wins) or are shared by
			// multiple items; each item stays unambiguously selectable by
			// its primary value.
			if name != "" && !primaryVals[equalFoldKey(name)] && nameCounts[nameKey(name)] == 1 {
				add(name, v)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out
}

// equalFoldKey canonicalizes s to a key that agrees with strings.EqualFold:
// each rune is replaced by the smallest rune in its unicode.SimpleFold orbit,
// so two strings produce identical keys iff strings.EqualFold(a, b) is true.
func equalFoldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		minR := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < minR {
				minR = f
			}
		}
		b.WriteRune(minR)
	}
	return b.String()
}

// primaryCandidateRefused reports whether a primary Tab candidate would be
// refused by CheckArgs for (tool, arg)'s schema format (or UUID format for
// the root --project-id flag), so Tab never offers a malformed ID from a list.
func (r *Registry) primaryCandidateRefused(tool, arg, v string) bool {
	if tool == "" && arg == "project_id" {
		return CheckUUIDArg(arg, v) != nil
	}
	return r.argRefused(tool, arg, v)
}

// completionNameFold reports whether (tool, arg) resolves secondary names
// case-insensitively: Decl.RefArgs (refByName), Decl.Completes entries with
// byName (such as list_interfaces filters), list_filters filterRef (listed),
// and subnet/image lookups completed via CompleteAny (such as subnet_delete
// and image_get) use strings.EqualFold, whereas VM name lookups from
// valueRefs / kindVM (resolveVM / listedVM) use exact case-sensitive equality.
func completionNameFold(tool, arg string, c completion) bool {
	if c.foldName {
		return true
	}
	if spec, ok := listSpecs[tool]; ok {
		for _, f := range spec.filters {
			if f.arg == arg && f.kind == filterRef {
				return true
			}
		}
	}
	return false
}

// completionItems are the id, name and path of each item of the list in a
// list tool's answer whose items carry field (the first such, by key): only
// those, never another field (a secret's value is not in secret_list, and
// would not be kept either). Another list beside it (notes, warnings) is
// not taken for it.
func completionItems(text, field string) []map[string]string {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rows, ok := m[k].([]any)
		if !ok {
			continue
		}
		var items []map[string]string
		for _, row := range rows {
			o, ok := row.(map[string]any)
			if !ok {
				continue
			}
			it := map[string]string{}
			for _, f := range []string{"id", "name", "path"} {
				if s, ok := o[f].(string); ok {
					it[f] = s
				}
			}
			items = append(items, it)
		}
		for _, it := range items {
			if it[field] != "" {
				return items
			}
		}
	}
	return nil
}

type completionCache struct {
	At    time.Time           `json:"at"`
	Items []map[string]string `json:"items"`
}

// readCompletionCache is the items kept at path and whether they are
// fresh (younger than completionTTL).
func readCompletionCache(path string) ([]map[string]string, bool) {
	if path == "" {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var c completionCache
	// The age of the cache is a decision on the wall clock (a TTL).
	if json.Unmarshal(data, &c) != nil || time.Since(c.At) > completionTTL {
		return nil, false
	}
	return c.Items, true
}

// writeCompletionCache keeps items at path, readable by the user alone.
func writeCompletionCache(path string, items []map[string]string) {
	if path == "" {
		return
	}
	data, err := json.Marshal(completionCache{At: time.Now(), Items: items})
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	_ = config.WriteFileAtomic(path, data, 0o600) // a link at path is replaced, not written through (R-67)
}
