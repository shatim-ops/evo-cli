// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

const parityVM = "00000000-0000-4000-8000-000000000001"

// parityCloud is previewCloud plus the reads destroy performs before its
// preview. No address is attached, so the preview does not bill a floating IP.
type parityCloud struct{ previewCloud }

func (parityCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: parityVM, Name: "web", Status: "running"}}, nil
}

func (parityCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

// GetImage: the image of previewCloud with the login and key fields evo
// deploy fills before it asks (it refuses an image without a login).
func (parityCloud) GetImage(_ context.Context, id string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{ID: id, Name: "Ubuntu 22.04", MinDisk: 20, MetadataFields: []provision.ImageMetadataField{
		{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
		{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
	}}, nil
}

// TestContract_PreviewParity: the preview of every tool that asks for
// consent — Mutating, and the two that reveal a secret (tools.IsSensitive)
// — is one preview on the four surfaces (spec REQ-6): its command with
// --dry-run --json (preview.details), 'evo tools call' with --dry-run
// --json, MCP over stdio and MCP over HTTP. The cases come from the
// registry; the arguments of each are parityArgs (the table of
// TestParity_JSONEqualsTool too), and a gated tool without an entry there
// fails the test, as does one whose preview any surface
// refuses. The one difference allowed is H7 of the closed list of
// the HTTP mode (docs/mcp.md): credential fields masked, and named in
// "redacted". deploy is checked in both states of the directory: no
// deployment (the preview prices a new VM) and a recorded one (it updates
// that VM); destroy both by vm_id (evo vm delete) and of the recorded
// deployment (evo destroy). The engine commands (evo deploy, evo destroy,
// engineCommands) ask at the engine's gate, after its checks, with the
// tool's answer as the details (spec REQ-4). The command and 'evo tools
// call' print the same envelope, except for a preview the CLI shows in its
// own words (a tool's "preview" object, or the engine's lines of an engine
// command: summary and lines differ, the details do not).
func TestContract_PreviewParity(t *testing.T) {
	world := withParityWorld(t)
	fakeKubeBinaries(t)
	srv := parityServers(t)

	reg := tools.New(nil)
	commands := commandsByTool()
	var cases []previewCase
	var bad []string
	for _, tl := range reg.Tools() {
		if !tl.Mutating && !tools.IsSensitive(tl) {
			continue
		}
		args, ok := parityArgs[tl.Name]
		if !ok {
			bad = append(bad, tl.Name+": asks for consent and has no entry in parityArgs")
			continue
		}
		cases = append(cases, previewCase{name: tl.Name, tool: tl, args: args, setup: paritySetup[tl.Name]})
	}
	for name := range parityArgs {
		if _, ok := reg.Lookup(name); !ok {
			bad = append(bad, name+": in parityArgs, but no tool")
		}
	}
	if dep, ok := reg.Lookup("deploy"); ok {
		cases = append(cases, previewCase{name: "deploy (deployment recorded)", tool: dep,
			args: parityArgs["deploy"], setup: recordDeployment})
	}
	if d, ok := reg.Lookup("destroy"); ok {
		cases = append(cases, previewCase{name: "destroy (deployment recorded)", tool: d,
			args: map[string]any{}, setup: recordDeployment})
	}
	// The command line of each case that is an engine command.
	engineTree := map[string][]string{
		"deploy":                        {"deploy"},
		"deploy (deployment recorded)":  {"deploy"},
		"destroy (deployment recorded)": {"destroy"},
	}

	counts := map[string]int{}
	masked := map[string]string{} // case → the fields H7 masks over HTTP
	for _, c := range cases {
		args := make(map[string]any, len(c.args))
		for k, v := range c.args {
			args[k] = v
		}
		teardown := func() {}
		if c.setup != nil {
			extra, done := c.setup(t, world)
			for k, v := range extra {
				args[k] = v
			}
			teardown = done
		}
		cmd := commands[c.tool.Name]
		pc := parityCommandOf(t, cmd.group, cmd.cmd, c.tool, args)
		if line, ok := engineTree[c.name]; ok {
			pc.tree, pc.engine = line, true
		}
		world.rt.takeWrites()
		why := comparePreviews(t, c.name, pc, srv, masked)
		teardown()
		if w := world.rt.takeWrites(); len(w) > 0 {
			bad = append(bad, c.name+": the preview wrote to the cloud: "+strings.Join(w, ", "))
		}
		if why != "" {
			bad = append(bad, why)
			continue
		}
		if c.name != c.tool.Name {
			continue // a second state of a tool already counted
		}
		switch {
		case tools.IsSensitive(c.tool):
			counts["sensitive"]++
		case pc.tree == nil:
			counts["mutating, no command yet (tools call)"]++
		default:
			counts["mutating with a command"]++
		}
	}
	keys := make([]string, 0, len(counts))
	total := 0
	for k, n := range counts {
		keys = append(keys, fmt.Sprintf("%s: %d", k, n))
		total += n
	}
	sort.Strings(keys)
	t.Logf("previews equal on every surface: %d (%s)", total, strings.Join(keys, "; "))
	names := make([]string, 0, len(masked))
	for name := range masked {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Logf("H7 over HTTP: %s masks %s", name, masked[name])
	}
	if len(bad) > 0 {
		t.Fatal(strings.Join(bad, "\n"))
	}
}

// The previews of provision and deploy carry the price and the names of
// the zone, the flavor and the image, read by the tool (spec REQ-7, owner's
// decision Q6): an agent approves a billable VM with the price the command
// shows, and 'evo vm create web --dry-run --json' gives what MCP gives,
// cost included. The fake has no price-calculation API: the estimate of
// the rate card with price_api_error, as deploy_plan gives it. In a
// directory that has a deployment, deploy updates its VM: no new VM, no
// preview of one.
func TestContract_PreviewPriceInTool(t *testing.T) {
	w := withParityWorld(t)
	srv := parityServers(t)
	writeFile(t, filepath.Join(w.dir, "docker-compose.yml"), "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
	for _, c := range []struct {
		tool, name, flavor string
		args               map[string]any
	}{
		{"provision", "app", "lowcost10-2-4", map[string]any{"name": "app"}},
		{"deploy", "evo-", "free-tier1", map[string]any{}}, // evo-<directory>, as evo deploy names it
	} {
		got := stdioDetails(t, srv.stdio, c.tool, c.args)
		var p engine.CreatePreview
		b, _ := json.Marshal(got["preview"])
		if err := json.Unmarshal(b, &p); err != nil || p.VM == nil {
			t.Fatalf("%s: no VM preview: %v", c.tool, got)
		}
		vm := p.VM
		if !strings.HasPrefix(p.Name, c.name) || vm.Zone.Name != "ru.AZ-1" || vm.Flavor.Name != c.flavor || vm.Flavor.VCPUs == 0 ||
			vm.Image.Name != "Ubuntu 22.04" || vm.Disk.SizeGB != 20 {
			t.Errorf("%s: names and sizes not read: %s", c.tool, b)
		}
		if p.Cost == nil || p.Cost.TotalMonthlyRub <= 0 || p.Cost.PriceAPIError == "" || p.CostNote != "evo rate-card estimate, not a bill" {
			t.Errorf("%s: not the rate-card estimate with price_api_error: %s", c.tool, b)
		}
	}

	newProcess()
	code, out, errOut := runCLI(t, "", "vm", "create", "app", "--dry-run", "--json")
	cli, ok := dryRunDetails(out)
	if code != 0 || !ok {
		t.Fatalf("evo vm create app --dry-run --json: exit %d %s %s", code, out, errOut)
	}
	mcpPreview := stdioDetails(t, srv.stdio, "provision", map[string]any{"name": "app"})
	if !isValidScopedPreviewToken(cli["preview_token"]) || !isValidScopedPreviewToken(mcpPreview["preview_token"]) {
		t.Fatalf("evo vm create / MCP provision invalid preview_token: cli=%#v mcp=%#v", cli["preview_token"], mcpPreview["preview_token"])
	}
	if cli["preview_token"] == mcpPreview["preview_token"] {
		t.Fatalf("separate provision previews reused the same preview_token %q", cli["preview_token"])
	}
	if cli["preview_id"] == nil || mcpPreview["preview_id"] == nil || cli["preview_id"] == mcpPreview["preview_id"] {
		t.Fatal("expected distinct provision preview IDs")
	}
	delete(cli, "preview_id")
	delete(mcpPreview, "preview_id")
	delete(cli, "preview_token")
	delete(mcpPreview, "preview_token")
	if !reflect.DeepEqual(cli, mcpPreview) {
		t.Errorf("evo vm create ≠ MCP provision: %s", valueDiff(cli, mcpPreview))
	}

	_, done := recordDeployment(t, w)
	defer done()
	if got := stdioDetails(t, srv.stdio, "deploy", map[string]any{}); got["status"] != "confirmation_required" || got["preview"] != nil {
		t.Errorf("deploy over a recorded deployment: %v", got)
	}
}

// unmaskHTTP takes back only what H7 masked and "redacted" names: no
// preview of the registry echoes a credential today, so the comparison of
// a masked answer is checked here.
func TestUnmaskHTTP(t *testing.T) {
	const mask = "[redacted over HTTP: start the server with --allow-secret-export]"
	stdio := map[string]any{"status": "confirmation_required", "user": map[string]any{"name": "app", "password": "p"},
		"users": []any{map[string]any{"password": "a"}, map[string]any{"password": "b"}}}
	h := map[string]any{"status": "confirmation_required", "user": map[string]any{"name": "app", "password": mask},
		"users":    []any{map[string]any{"password": mask}, map[string]any{"password": mask}},
		"redacted": []any{"user.password", "users[].password"}}
	got, why := unmaskHTTP(h, stdio)
	if why != "" || !reflect.DeepEqual(got, stdio) {
		t.Errorf("unmasked %v (%s), want %v", got, why, stdio)
	}
	// A field named but not masked, or masked but not named, is a difference.
	h["redacted"] = []any{"user.name"}
	if _, why := unmaskHTTP(h, stdio); why == "" {
		t.Error("user.name is named in redacted but not masked: no difference reported")
	}
	h["redacted"] = []any{"user.password"}
	if got, _ := unmaskHTTP(h, stdio); reflect.DeepEqual(got, stdio) {
		t.Error("users[].password is masked but not named: the answers compare equal")
	}
}

type previewCase struct {
	name  string
	tool  tools.Tool
	args  map[string]any
	setup func(t *testing.T, w parityWorld) (map[string]any, func())
}

// comparePreviews runs one case on the four surfaces and says what differs
// ("" when nothing does).
func comparePreviews(t *testing.T, name string, pc parityCommand, srv parityMCP, masked map[string]string) string {
	t.Helper()
	got := map[string]map[string]any{}
	var lines []string
	newProcess()
	callCode, callOut, callErr := runCLI(t, "", append([]string{"--dry-run", "--json"}, pc.call...)...)
	call, ok := dryRunDetails(callOut)
	if !ok {
		return fmt.Sprintf("%s: evo %s --dry-run --json gave no preview: exit %d out=%s err=%s",
			name, strings.Join(pc.call, " "), callCode, clipLine(callOut), clipLine(callErr))
	}
	got["tools"] = call
	if pc.tree != nil {
		newProcess()
		treeCode, treeOut, treeErr := runCLI(t, "", append([]string{"--dry-run", "--json"}, pc.tree...)...)
		tree, ok := dryRunDetails(treeOut)
		if !ok {
			return fmt.Sprintf("%s: evo %s --dry-run --json gave no preview: exit %d out=%s err=%s",
				name, strings.Join(pc.tree, " "), treeCode, clipLine(treeOut), clipLine(treeErr))
		}
		got["cli"] = tree
		_, structured := call["preview"]
		if pc.engine {
			// An engine command prints the engine's steps and warnings as
			// it always did (JSON lines with --json) and shows the preview
			// in the engine's words: the code and the details are the
			// tool's.
			if why := jsonImpure("", treeErr); why != "" {
				lines = append(lines, fmt.Sprintf("%s: evo %s --dry-run --json: %s", name, strings.Join(pc.tree, " "), why))
			}
			treeErr, callErr, structured = "", "", true
		}
		if treeCode != callCode || treeErr != callErr || !structured && treeOut != callOut {
			lines = append(lines, fmt.Sprintf("%s: evo %s ≠ evo %s (--dry-run --json):\n  tree: exit %d out=%s err=%s\n  call: exit %d out=%s err=%s",
				name, strings.Join(pc.tree, " "), strings.Join(pc.call, " "),
				treeCode, clipLine(treeOut), clipLine(treeErr), callCode, clipLine(callOut), clipLine(callErr)))
		}
	}
	got["stdio"] = stdioDetails(t, srv.stdio, pc.tool.Name, pc.args)
	got["http --allow-secret-export"] = httpDetails(t, srv.export, pc.tool.Name, pc.args)
	h := httpDetails(t, srv.http, pc.tool.Name, pc.args)
	if pc.tool.Decl.Embedded {
		for surface, answer := range map[string]map[string]any{"http": h, "http --allow-secret-export": got["http --allow-secret-export"]} {
			if !h18Refused(answer) {
				lines = append(lines, name+": "+surface+": expected H18 refusal before preview: "+clipLine(fmt.Sprint(answer)))
			}
		}
		delete(got, "http --allow-secret-export")
	} else if httpDisabled()[pc.tool.Name] || pc.tool.Name == "k8s_kubeconfig" && tools.NeedsConsent(pc.tool, pc.args) {
		// H5: disabled over HTTP, before its preview.
		if msg, _ := h["error"].(string); h["status"] != "error" || !strings.Contains(msg, "is disabled over HTTP") {
			lines = append(lines, name+": http: not the refusal of H5: "+clipLine(fmt.Sprint(h)))
		}
	} else {
		if r, ok := h["redacted"]; ok {
			masked[name] = fmt.Sprint(r)
		}
		h, why := unmaskHTTP(h, got["stdio"])
		if why != "" {
			lines = append(lines, name+": http: "+why)
		}
		got["http"] = h
	}
	if got["cli"] != nil && got["cli"]["preview_id"] != nil {
		// preview_id is a random per-call consent UUID issued on stateful
		// surfaces (CLI, tools call, stdio MCP), omitted on stateless HTTP.
		for _, surf := range []string{"cli", "tools", "stdio"} {
			if m := got[surf]; m != nil {
				if pid, _ := m["preview_id"].(string); pid == "" {
					lines = append(lines, name+": "+surf+": missing preview_id")
				}
				delete(m, "preview_id")
			}
		}
		for _, surf := range []string{"http", "http --allow-secret-export"} {
			if m := got[surf]; m != nil {
				delete(m, "preview_id")
			}
		}
	}
	if tokErrs := normalizePreviewTokens(name, pc.tool.Name, got); len(tokErrs) > 0 {
		lines = append(lines, tokErrs...)
	}
	if why := parityDiff(name, got); why != "" {
		lines = append(lines, why)
	}
	return strings.Join(lines, "\n")
}

func isValidDeployPreviewToken(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isValidScopedPreviewToken(v any) bool {
	s, ok := v.(string)
	if !ok || !strings.HasPrefix(s, "pt-") || len(s) != 27 {
		return false
	}
	for i := 3; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// normalizePreviewTokens validates and normalizes per-issuance preview_token
// values for confirmable deploy (MCP transports) and provision/deploy_apply
// (all surfaces). Other tools (including destroy) are left untouched so any
// unexpected preview_token is caught by parityDiff.
func normalizePreviewTokens(name, toolName string, got map[string]map[string]any) []string {
	switch toolName {
	case "deploy":
		var errs []string
		for _, surf := range []string{"stdio", "http", "http --allow-secret-export"} {
			m := got[surf]
			if m == nil || m["status"] != "confirmation_required" {
				continue
			}
			raw, present := m["preview_token"]
			if !present {
				errs = append(errs, name+": "+surf+": missing preview_token")
				continue
			}
			if !isValidDeployPreviewToken(raw) {
				errs = append(errs, fmt.Sprintf("%s: %s: invalid preview_token %T (%v)", name, surf, raw, raw))
				continue
			}
			delete(m, "preview_token")
		}
		return errs
	case "provision", "deploy_apply":
		var errs []string
		surfs := []string{"cli", "tools", "stdio", "http", "http --allow-secret-export"}
		anyToken := false
		for _, surf := range surfs {
			if m := got[surf]; m != nil && m["status"] == "confirmation_required" {
				if _, ok := m["preview_token"]; ok {
					anyToken = true
					break
				}
			}
		}
		if !anyToken {
			return nil
		}
		for _, surf := range surfs {
			m := got[surf]
			if m == nil || m["status"] != "confirmation_required" {
				continue
			}
			raw, present := m["preview_token"]
			if !present {
				errs = append(errs, name+": "+surf+": missing preview_token")
				continue
			}
			if !isValidScopedPreviewToken(raw) {
				errs = append(errs, fmt.Sprintf("%s: %s: invalid preview_token %T (%v)", name, surf, raw, raw))
				continue
			}
			delete(m, "preview_token")
		}
		return errs
	default:
		return nil
	}
}

func stripValidatedDeployPreviewToken(t *testing.T, obj map[string]any) {
	t.Helper()
	if obj["status"] != "confirmation_required" {
		t.Fatalf("deploy preview status = %v, want confirmation_required", obj["status"])
	}
	raw, present := obj["preview_token"]
	if !present || !isValidDeployPreviewToken(raw) {
		t.Fatalf("deploy MCP preview missing or invalid preview_token: %#v", raw)
	}
	delete(obj, "preview_token")
}

func TestContract_PreviewParity_PreviewTokenEnforcement(t *testing.T) {
	const validToken = "0123456789abcdef0123456789abcdef"

	t.Run("toolTextObject_preserves_preview_token", func(t *testing.T) {
		raw := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"status\":\"confirmation_required\",\"preview_token\":\"` + validToken + `\",\"approval\":{\"note\":\"x\"}}"}]}}`)
		obj, err := toolTextObject(raw)
		if err != nil {
			t.Fatalf("toolTextObject error: %v", err)
		}
		if obj["preview_token"] != validToken {
			t.Fatalf("toolTextObject stripped preview_token: %v", obj)
		}
		if _, hasApproval := obj["approval"]; hasApproval {
			t.Fatalf("toolTextObject kept approval: %v", obj)
		}
	})

	t.Run("extra_preview_token_on_destroy_caught_by_parityDiff", func(t *testing.T) {
		got := map[string]map[string]any{
			"cli":   {"status": "confirmation_required", "vm_id": parityVM},
			"tools": {"status": "confirmation_required", "vm_id": parityVM},
			"stdio": {"status": "confirmation_required", "vm_id": parityVM, "preview_token": validToken},
			"http":  {"status": "confirmation_required", "vm_id": parityVM, "preview_token": validToken},
		}
		if errs := normalizePreviewTokens("destroy", "destroy", got); len(errs) != 0 {
			t.Fatalf("unexpected normalize errors for destroy: %v", errs)
		}
		if _, ok := got["stdio"]["preview_token"]; !ok {
			t.Fatal("normalizePreviewTokens stripped preview_token from destroy")
		}
		if diff := parityDiff("destroy", got); !strings.Contains(diff, "preview_token") {
			t.Fatalf("parityDiff missed extra preview_token on destroy: %q", diff)
		}
	})

	t.Run("missing_preview_token_on_deploy_fails", func(t *testing.T) {
		got := map[string]map[string]any{
			"cli":                        {"status": "confirmation_required", "update": false},
			"tools":                      {"status": "confirmation_required", "update": false},
			"stdio":                      {"status": "confirmation_required", "update": false},
			"http":                       {"status": "confirmation_required", "update": false, "preview_token": validToken},
			"http --allow-secret-export": {"status": "confirmation_required", "update": false, "preview_token": validToken},
		}
		errs := normalizePreviewTokens("deploy", "deploy", got)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "stdio: missing preview_token") {
			t.Fatalf("normalizePreviewTokens errs = %v, want stdio missing preview_token", errs)
		}
	})

	t.Run("invalid_preview_token_on_deploy_fails", func(t *testing.T) {
		for _, bad := range []any{"", "not-a-valid-hex-token", 12345, strings.ToUpper(validToken)} {
			got := map[string]map[string]any{
				"cli":   {"status": "confirmation_required", "update": false},
				"stdio": {"status": "confirmation_required", "update": false, "preview_token": bad},
			}
			errs := normalizePreviewTokens("deploy", "deploy", got)
			if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "invalid preview_token") {
				t.Fatalf("bad token %#v: errs = %v, want invalid preview_token", bad, errs)
			}
		}
	})

	t.Run("valid_preview_token_on_deploy_normalizes_cleanly", func(t *testing.T) {
		got := map[string]map[string]any{
			"cli":                        {"status": "confirmation_required", "update": false},
			"tools":                      {"status": "confirmation_required", "update": false},
			"stdio":                      {"status": "confirmation_required", "update": false, "preview_token": validToken},
			"http":                       {"status": "confirmation_required", "update": false, "preview_token": "fedcba9876543210fedcba9876543210"},
			"http --allow-secret-export": {"status": "confirmation_required", "update": false, "preview_token": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		}
		if errs := normalizePreviewTokens("deploy", "deploy", got); len(errs) != 0 {
			t.Fatalf("valid deploy tokens failed: %v", errs)
		}
		if diff := parityDiff("deploy", got); diff != "" {
			t.Fatalf("parityDiff on normalized deploy = %q, want empty", diff)
		}
	})
}

// unmaskHTTP is the HTTP answer as stdio gives it, where H7 is the
// difference: each field "redacted" names is masked over HTTP (and only
// those), and takes the stdio value back; "redacted" itself goes.
func unmaskHTTP(h, stdio map[string]any) (map[string]any, string) {
	raw, ok := h["redacted"]
	if !ok {
		return h, ""
	}
	out := deepCopy(h).(map[string]any)
	delete(out, "redacted")
	list, _ := raw.([]any)
	if len(list) == 0 {
		return out, fmt.Sprintf("redacted is %v, not a list of fields", raw)
	}
	var bad []string
	for _, p := range list {
		path, _ := p.(string)
		if why := restoreAt(out, stdio, strings.Split(path, ".")); why != "" {
			bad = append(bad, path+": "+why)
		}
	}
	return out, strings.Join(bad, "; ")
}

// restoreAt puts the stdio value back at the path (a "[]" suffix: each
// element of a list) after checking that HTTP masked it there.
func restoreAt(h, s any, path []string) string {
	key, each := strings.CutSuffix(path[0], "[]")
	hm, ok1 := h.(map[string]any)
	sm, ok2 := s.(map[string]any)
	if !ok1 || !ok2 {
		return "not an object on both transports"
	}
	if each {
		ha, ok1 := hm[key].([]any)
		sa, ok2 := sm[key].([]any)
		if !ok1 || !ok2 || len(ha) != len(sa) {
			return "not the same list on both transports"
		}
		for i := range ha {
			if len(path) == 1 {
				if !masked(ha[i]) {
					return "an element is not masked"
				}
				ha[i] = sa[i]
				continue
			}
			if why := restoreAt(ha[i], sa[i], path[1:]); why != "" {
				return why
			}
		}
		return ""
	}
	if len(path) > 1 {
		return restoreAt(hm[key], sm[key], path[1:])
	}
	if !masked(hm[key]) {
		return "named in redacted, but not masked"
	}
	hm[key] = deepCopy(sm[key])
	return ""
}

// masked: every string in v is the mask of H7: over HTTP or on a
// --read-only server.
func masked(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.HasPrefix(x, "[redacted over HTTP") || x == "[redacted on this --read-only server]"
	case []any:
		for _, e := range x {
			if !masked(e) {
				return false
			}
		}
		return len(x) > 0
	case map[string]any:
		for _, e := range x {
			if !masked(e) {
				return false
			}
		}
		return len(x) > 0
	}
	return false
}

func deepCopy(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// treeCommand is the command of a tool in the trees.
type treeCommand struct {
	group treeGroup
	cmd   treeCmd
}

var (
	commandsByToolMu    sync.Mutex
	commandsByToolCache = map[string]map[string]treeCommand{}
)

// commandsByTool are the commands of the trees by tool name.
func commandsByTool() map[string]treeCommand {
	lang := i18n.Lang()
	commandsByToolMu.Lock()
	if cached, ok := commandsByToolCache[lang]; ok {
		commandsByToolMu.Unlock()
		return cached
	}
	commandsByToolMu.Unlock()
	out := map[string]treeCommand{}
	for _, g := range allTreeGroups() {
		for _, c := range g.Cmds {
			out[c.Tool] = treeCommand{group: g, cmd: c}
		}
	}
	commandsByToolMu.Lock()
	commandsByToolCache[lang] = out
	commandsByToolMu.Unlock()
	return out
}

// parityMCP are the MCP servers of the parity tests, on the engines of the
// tools (toolEngine: the fake cloud of the world): over stdio, over HTTP as
// it starts by default, and over HTTP with --allow-secret-export (no H5,
// H6, H7: the answers as over stdio).
type parityMCP struct {
	stdio        *mcp.Server
	http, export *httptest.Server
}

// newParityServer builds a fresh stdio server with its own registry and
// consent state. Only HTTP tests need a listener and sessions.
func newParityServer() *mcp.Server {
	factory := func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		return toolEngine(o)
	}
	s := mcp.New(factory, "test")
	declareStateDir(s)
	return s
}

func parityServers(t *testing.T) parityMCP {
	t.Helper()
	serve := func(opts mcp.HTTPOptions) *httptest.Server {
		opts.BearerToken = "parity-token"
		h := mcp.NewHTTPHandler(newParityServer(), opts)
		ts := httptest.NewServer(h)
		t.Cleanup(func() {
			h.Close()
			ts.Close()
		})
		return ts
	}
	return parityMCP{stdio: newParityServer(), http: serve(mcp.HTTPOptions{}),
		export: serve(mcp.HTTPOptions{AllowSecretExport: true})}
}

// httpDisabled are the tools the HTTP mode disables without
// --allow-secret-export (H5 of mcp.HTTPRestrictions): they answer a refusal
// there instead of their preview.
func httpDisabled() map[string]bool {
	out := map[string]bool{}
	for _, r := range mcp.HTTPRestrictions {
		if r.ID == "H5" {
			for _, name := range r.Tools {
				out[name] = true
			}
		}
	}
	return out
}

// fakeKubeBinaries puts kubectl and helm on PATH: over HTTP, k8s_kubectl,
// k8s_apply and k8s_helm refuse when the server has none (H1), before the
// preview. The previews never run them.
func fakeKubeBinaries(t *testing.T) {
	t.Helper()
	putFakeKube(t, "exit 1")
}

// putFakeKube puts kubectl and helm that run the shell line body first on
// PATH. On Windows they are .bat files: exec.LookPath finds a name there
// only with an extension of PATHEXT, and would find the kubectl of the CI
// runner instead, which waits on a cluster that is not there.
func putFakeKube(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"kubectl", "helm"} {
		file, script := name, "#!/bin/sh\n"+body+"\n"
		if runtime.GOOS == "windows" {
			file, script = name+".bat", "@"+body+"\r\n"
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A test that ran a real kubectl would wait on a cluster, not fail.
	for _, name := range []string{"kubectl", "helm"} {
		if p, err := exec.LookPath(name); err != nil || filepath.Dir(p) != dir {
			t.Fatalf("fake %s is not first on PATH: %q, %v", name, p, err)
		}
	}
}

// parityWorld is the directory of the parity tests: the working directory
// (the state of deploy), HOME and the configuration; rt is the fake of
// every API, which also counts the writes that reach it.
type parityWorld struct {
	dir string
	rt  *parityRT
}

// withParityWorld: a project, a zone and an image configured, a token
// without IAM, the reads of the previews answered by previewCloud and the
// rest of the compute API, and every other API, by parityRT.
func withParityWorld(t *testing.T) parityWorld {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLOUDRU_CONFIG_DIR", home)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	t.Setenv("CLOUDRU_REGION", pvZone)
	t.Setenv("CLOUDRU_IMAGE_ID", pvImage)
	t.Setenv("CLOUDRU_FLAVOR", "")
	t.Setenv("CLOUDRU_DISK_SIZE", "")
	// The gateway pins previews to a credential snapshot, even with fake IAM.
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
	t.Setenv("EVO_LANG", "en")
	// Object Storage: the previews of s3_rm and s3_bucket_delete look the
	// object and the bucket up (D26).
	t.Setenv("CLOUDRU_S3_ACCESS_KEY", "parity-access")
	t.Setenv("CLOUDRU_S3_SECRET_KEY", "parity-secret")
	t.Chdir(home)
	rt := &parityRT{addon: &addonAPI{}}
	oldRT := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	// Both buildEngine and the shared compute client retry on this schedule.
	newAdapter := newComputeAdapter
	newComputeAdapter = func(client *http.Client, baseURL string) *provision.CloudRuAdapter {
		a := newAdapter(client, baseURL)
		a.Backoff = time.Microsecond
		return a
	}
	t.Cleanup(func() { newComputeAdapter = newAdapter })
	compute := newComputeAdapter(&http.Client{Transport: rt}, "")
	compute.SetToken("fake-token")
	old := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		e, err := buildEngine(o)
		if err != nil {
			return nil, err
		}
		e.Auth, e.Cloud = previewToken{}, parityCloud{previewCloud{CloudAPI: compute}}
		// No host is reached: SSH and the health checks of deploy are fakes,
		// as the cloud is (TestParityWorlds_NoProductionWaits).
		e.Deployer = parityDeployer{}
		e.Probe = healthyProbe
		e.Timings = parityTimings
		return e, nil
	}
	t.Cleanup(func() {
		toolEngine, httpretry.DefaultBase = old, oldRT
		// A request without a fixture would get the empty list and a tool
		// that misreads it would still pass parity (delta audit 1.2.3).
		for _, req := range rt.takeUnknown() {
			t.Errorf("parity world: no fixture for %s — add it to the fixtures, parityAnswers or, for a list that stays empty, parityEmptyLists", req)
		}
	})
	stoppedClock(t)
	return parityWorld{dir: home, rt: rt}
}

// stoppedClock stops clock.Now at one moment for the whole test: two calls
// the parity tests compare read the same time, so a value of the time in
// an answer (a default name, the TTL of the token, a duration) is the same
// in both, not masked, and a minute boundary between the calls under -race
// changes nothing (TestReadOnly_EveryTool, 1.2.2, #190). The world of
// internal/tools stops it the same way (TestJournal_AnswerSameOnOffAndBroken);
// a value that still differs reads the wall clock (FB140-6).
func stoppedClock(t *testing.T) {
	stopped := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := clock.Now
	clock.Now = func() time.Time { return stopped }
	t.Cleanup(func() { clock.Now = old })
}

// healthyProbe answers every port of deploy's health check healthy.
func healthyProbe(_ context.Context, _ string, ports []int, _ time.Duration) []verify.ProbeResult {
	out := make([]verify.ProbeResult, len(ports))
	for i, port := range ports {
		out[i] = verify.ProbeResult{Port: port, StatusCode: 200, Healthy: true, Protocol: "http"}
	}
	return out
}

// parityTimings are the waits of the parity worlds' engines: every field
// set, since a zero one is the production wait, which the fakes answering
// at once only turn into sleep (TestParityWorlds_NoProductionWaits).
// Allow the full fixture ceiling for a real-clock confirmation (e.g. over
// loopback HTTP). Tests exercising the deadline use virtual time instead.
var parityTimings = engine.Timings{
	VMPollInterval: 2 * time.Millisecond, VMPollTimeout: 50 * time.Millisecond, VMProgressInterval: time.Second,
	IfacePollInterval: time.Millisecond, FIPRetryInterval: time.Millisecond, FIPLookupInterval: time.Millisecond,
	FIPPollInterval: time.Millisecond, FIPSettleTimeout: 20 * time.Millisecond, SSHRetryInterval: time.Millisecond, SSHSlowNote: time.Second,
	SettleDelay: time.Millisecond, VerifyTimeout: 50 * time.Millisecond,
	DockerPollInterval: time.Millisecond, DockerWaitTimeout: 50 * time.Millisecond, StagePollInterval: time.Millisecond,
	DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second,
	DeletableWaitTimeout: 50 * time.Millisecond, DeletablePollInterval: time.Millisecond,
	StatusRefreshTimeout: 50 * time.Millisecond,
}

func stdioDetails(t *testing.T, s *mcp.Server, name string, args map[string]any) map[string]any {
	t.Helper()
	return toolTextDetails(t, name, stdioRaw(t, s, name, args))
}

// stdioRaw is the raw answer of one tools/call to name over stdio.
func stdioRaw(t *testing.T, s *mcp.Server, name string, args map[string]any) []byte {
	t.Helper()
	flagJSON, flagDryRun, flagYes = false, false, false
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	return runStdio(t, s, body)
}

func httpDetails(t *testing.T, ts *httptest.Server, name string, args map[string]any) map[string]any {
	t.Helper()
	return toolTextDetails(t, name+" http", httpRaw(t, ts, name, args))
}

func httpRaw(t *testing.T, ts *httptest.Server, name string, args map[string]any) []byte {
	t.Helper()
	return httpInSession(t, ts, name, args, "")
}

func approvedStdioRaw(t *testing.T, s *mcp.Server, name string, args map[string]any) []byte {
	t.Helper()
	args = copyArgs(args)
	delete(args, "preview_id")
	delete(args, "confirmed")
	preview := stdioDetails(t, s, name, args)
	if preview["preview_id"] == nil {
		t.Fatalf("%s: expected approval ID, got %v", name, preview)
	}
	args["confirmed"] = true
	args["preview_id"] = preview["preview_id"]
	return stdioRaw(t, s, name, args)
}

func approvedHTTPRaw(t *testing.T, ts *httptest.Server, name string, args map[string]any) []byte {
	t.Helper()
	_, sid := parityPost(t, ts, []byte(stdioInit), "")
	args = copyArgs(args)
	delete(args, "confirmed")
	delete(args, "preview_id")
	preview := toolTextDetails(t, name, httpInSession(t, ts, name, args, sid))
	if sid == "" || preview["preview_id"] == nil {
		t.Fatalf("%s: expected session and approval ID, got %v", name, preview)
	}
	args["confirmed"] = true
	args["preview_id"] = preview["preview_id"]
	return httpInSession(t, ts, name, args, sid)
}

func httpInSession(t *testing.T, ts *httptest.Server, name string, args map[string]any, sid string) []byte {
	t.Helper()
	flagJSON, flagDryRun, flagYes = false, false, false
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	raw, _ := parityPost(t, ts, body, sid)
	return raw
}

func parityPost(t *testing.T, ts *httptest.Server, body []byte, sid string) ([]byte, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer parity-token")
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw, resp.Header.Get("Mcp-Session-Id")
}

func toolTextDetails(t *testing.T, name string, raw []byte) map[string]any {
	t.Helper()
	obj, err := toolTextObject(raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return obj
}

// toolTextObject is the object a tools/call answer carries in its text,
// without the approval field the server adds to every
// confirmation_required answer (docs/mcp.md «Подтверждения»; the CLI
// envelope does not have it, and it is not part of preview.details). An
// answer that is not a tool result, or whose text is not an object (logs
// print lines), is an error.
func toolTextObject(raw []byte) (map[string]any, error) {
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &resp) != nil || resp.Error != nil || len(resp.Result.Content) == 0 {
		return nil, fmt.Errorf("not a tool result: %s", clipLine(string(raw)))
	}
	var obj map[string]any
	if json.Unmarshal([]byte(resp.Result.Content[0].Text), &obj) != nil {
		return nil, fmt.Errorf("tool text is not an object: %s", clipLine(resp.Result.Content[0].Text))
	}
	delete(obj, "approval")
	return obj, nil
}

func parityDiff(name string, got map[string]map[string]any) string {
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	baseName := keys[0]
	base := got[baseName]
	if base == nil {
		return name + ": " + baseName + " produced no preview"
	}
	var lines []string
	for _, k := range keys[1:] {
		other := got[k]
		if other == nil {
			lines = append(lines, name+": "+k+" produced no preview")
			continue
		}
		bk, ok := keySet(base), keySet(other)
		if !reflect.DeepEqual(bk, ok) {
			lines = append(lines, name+": key set "+baseName+" vs "+k+": "+strings.Join(bk, ",")+" | "+strings.Join(ok, ","))
			continue
		}
		if !reflect.DeepEqual(base, other) {
			lines = append(lines, name+": values differ "+baseName+" vs "+k+": "+valueDiff(base, other))
		}
	}
	return strings.Join(lines, "\n")
}

func valueDiff(a, b map[string]any) string {
	var parts []string
	for _, k := range keySet(a) {
		if reflect.DeepEqual(a[k], b[k]) {
			continue
		}
		am, aok := a[k].(map[string]any)
		bm, bok := b[k].(map[string]any)
		if aok && bok {
			extra := ""
			if !reflect.DeepEqual(keySet(am), keySet(bm)) {
				extra = " keys " + strings.Join(keySet(am), ",") + " | " + strings.Join(keySet(bm), ",") + " "
			}
			parts = append(parts, k+"{"+extra+valueDiff(am, bm)+"}")
			continue
		}
		ab, _ := json.Marshal(a[k])
		bb, _ := json.Marshal(b[k])
		parts = append(parts, k+" ["+clipLine(string(ab))+" | "+clipLine(string(bb))+"]")
	}
	return strings.Join(parts, "; ")
}

// textDiff names what differs between two answers: the keys of two JSON
// objects with both values (valueDiff), else both texts clipped. Two
// clipped texts hid the one key that differed (TestReadOnly_EveryTool,
// 1.2.2, #190).
func textDiff(a, b string) string {
	am, bm := parseObject(a), parseObject(b)
	if am != nil && bm != nil {
		if d := valueDiff(am, bm); d != "" {
			return d
		}
		if ka, kb := keySet(am), keySet(bm); !reflect.DeepEqual(ka, kb) {
			return "keys " + strings.Join(ka, ",") + " | " + strings.Join(kb, ",")
		}
	}
	return "\n  a: " + clipLine(a) + "\n  b: " + clipLine(b)
}

func keySet(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// createWithApproval exercises the preview and the signed-off send on
// the same server. A receipt can settle the call before consent is needed.
func createWithApproval(t *testing.T, s *mcp.Server, params map[string]any) (roAnswer, []string) {
	t.Helper()
	name := params["name"].(string)
	args := params["arguments"].(map[string]any)
	if args["confirmed"] == true {
		delete(args, "confirmed")
		preview := stdioDetails(t, s, name, args)
		args["confirmed"] = true
		if id := preview["preview_id"]; id != nil {
			args["preview_id"] = id
		}
	}
	return (roServers{}).stdio(t, s, "tools/call", params)
}
